package nodecache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/warm"
)

const (
	// maxImageMessage is the bound of NodeImageStatus.message, which counts characters.
	maxImageMessage = 128

	msgNoPuller    = "this agent pulls no image: it runs without --warm-image"
	msgPullTimeout = "not Present %s after the reader was created: %s"
	msgPullCreate  = "create the pull reader: "
)

// Pulls pulls images onto the node through pull readers, as warm.Puller does.
type Pulls interface {
	// List returns the pull readers on the node.
	List(context.Context) ([]warm.Pull, error)
	// Start creates the pull reader of an image. A pod of its name counts as started only if it is this node's
	// reader of the image.
	Start(context.Context, v1alpha1.ImageRef) error
	// Stop deletes a pull reader.
	Stop(context.Context, warm.Pull) error
}

// pullFailure is an image's last failed pull in this agent's life, from which its next pull waits a backoff.
type pullFailure struct {
	// n counts consecutive failures.
	n  int
	at time.Time
	// reader is the pull reader that failed, so that a failed reader counts once while the cache still shows it. It is
	// empty when the reader's create failed.
	reader  types.UID
	message string
	// readerFailed is set once a reader of the image failed or outlived the deadline, or the status said Failed when
	// this agent started. The image then stays Failed, with its last message, through its retries until one succeeds:
	// a retry that said Pulling would keep the node's warming taint once more at every retry.
	readerFailed bool
}

// pullEnd is a pull that ended, and its reader, which has no UID when its create failed.
type pullEnd struct {
	status v1alpha1.NodeImageStatus
	reader warm.Pull
}

// decideImages returns the pull state of each image in the spec, and when to look again. A reader whose container
// started gives its image Present, and one that ended without a start, or had not started within the deadline,
// Failed. Either is deleted once the status says so. An image with no reader keeps Present from the status, as the
// node's disk does not show a pull, waits out its backoff after a failure, or gets a reader. An image is Pulling only
// until a reader of it fails: its retries say Failed. A reader of an image that the spec does not list is deleted.
func decideImages(o observed, p *plan) ([]v1alpha1.NodeImageStatus, time.Duration) {
	next := idleInterval
	p.pullFailures = map[v1alpha1.ImageRef]pullFailure{}
	listed := map[v1alpha1.ImageRef]bool{}
	for _, im := range o.images {
		listed[im.Ref] = true
	}
	readers := map[v1alpha1.ImageRef]warm.Pull{}
	for _, r := range o.pulls {
		if _, dup := readers[r.Ref]; dup || !listed[r.Ref] {
			if !r.Deleting {
				p.stopPulls = append(p.stopPulls, r)
			}
			continue
		}
		readers[r.Ref] = r
	}
	prev := map[v1alpha1.ImageRef]v1alpha1.NodeImageStatus{}
	for _, st := range o.prev.Images {
		prev[st.Ref] = st
	}

	var out []v1alpha1.NodeImageStatus
	for _, im := range o.images {
		ref := im.Ref
		last := prev[ref]
		f, failed := o.pullFailures[ref]
		if !failed && last.Phase == v1alpha1.ImageFailed {
			// The previous agent's failure, whose backoff went with it: the image is pulled again at once.
			f, failed = pullFailure{message: last.Message, readerFailed: true}, true
		}
		st := v1alpha1.NodeImageStatus{Ref: ref, Phase: v1alpha1.ImagePulling}
		if f.readerFailed {
			st = v1alpha1.NodeImageStatus{Ref: ref, Phase: v1alpha1.ImageFailed, Message: f.message}
		}
		r, running := readers[ref]
		createErr, created := o.started[ref]
		retryAt := f.at.Add(backoff(f.n))
		switch {
		case !o.pulling:
			st.Phase, st.Message = v1alpha1.ImageFailed, msgNoPuller
		case created && createErr != nil:
			st.Phase, st.Message = v1alpha1.ImageFailed, clipStart(msgPullCreate, createErr.Error())
			f.n, f.at, f.reader, f.message, failed = f.n+1, o.now, "", st.Message, true
			p.pulled = append(p.pulled, pullEnd{status: st})
		case created:
			// The cache shows the new reader on a later pass.
		case running && (!r.StartedAt.IsZero() || last.Phase == v1alpha1.ImagePresent):
			// An image that is Present gets no reader, so a reader of one the status says Present has started, even
			// once the kubelet no longer shows it, as after it lost track of the container.
			st = last
			if last.Phase != v1alpha1.ImagePresent {
				st = v1alpha1.NodeImageStatus{Ref: ref, Phase: v1alpha1.ImagePresent,
					PullSeconds: int32(math.Round(max(r.StartedAt.Sub(r.Created), 0).Seconds()))}
				p.pulled = append(p.pulled, pullEnd{status: st, reader: r})
			}
			failed = false
			if !r.Deleting {
				p.stopPulls = append(p.stopPulls, r)
			}
		case running && r.Deleting && (r.Ended || o.now.Before(r.Created.Add(o.pullDeadline))):
			// Deleted once the status said Failed, or by someone else before it started. One that stays Terminating
			// fails at the deadline, as a reader that waits does.
			if last.Phase != "" {
				st = last
			}
			if !r.Ended {
				next = min(next, r.Created.Add(o.pullDeadline).Sub(o.now))
			}
		case running && (r.Ended || !o.now.Before(r.Created.Add(o.pullDeadline))):
			msg := r.Message
			if !r.Ended {
				msg = fmt.Sprintf(msgPullTimeout, o.pullDeadline, r.Message)
			}
			st.Phase, st.Message = v1alpha1.ImageFailed, clip(msg)
			if !failed || f.reader != r.UID {
				f, failed = pullFailure{n: f.n + 1, at: o.now, reader: r.UID, message: st.Message, readerFailed: true}, true
				p.pulled = append(p.pulled, pullEnd{status: st, reader: r})
			}
			if !r.Deleting {
				p.stopPulls = append(p.stopPulls, r)
			}
		case running:
			next = min(next, r.Created.Add(o.pullDeadline).Sub(o.now))
		case failed && o.now.Before(retryAt):
			st.Phase, st.Message = v1alpha1.ImageFailed, f.message
		case last.Phase == v1alpha1.ImagePresent:
			st = last
		default:
			p.startPulls = append(p.startPulls, ref)
		}
		if failed {
			p.pullFailures[ref] = f
		}
		if retry := f.at.Add(backoff(f.n)).Sub(o.now); failed && st.Phase == v1alpha1.ImageFailed && retry > 0 {
			next = min(next, retry)
		}
		out = append(out, st)
	}
	return out, next
}

// clip keeps m within the bound of NodeImageStatus.message.
func clip(m string) string {
	if utf8.RuneCountInString(m) <= maxImageMessage {
		return m
	}
	return string([]rune(m)[:maxImageMessage-1]) + "…"
}

// clipStart keeps prefix and the end of m within the bound of NodeImageStatus.message: an API server's error starts
// with the pod's kind and name, and ends with why it refused the pod.
func clipStart(prefix, m string) string {
	keep := maxImageMessage - utf8.RuneCountInString(prefix)
	if r := []rune(m); len(r) > keep {
		m = "…" + string(r[len(r)-keep+1:])
	}
	return prefix + m
}

// startPulls creates the pull reader of each image, and returns each create's error.
func (r *Reconciler) startPulls(ctx context.Context, refs []v1alpha1.ImageRef) map[v1alpha1.ImageRef]error {
	out := make(map[v1alpha1.ImageRef]error, len(refs))
	for _, ref := range refs {
		err := r.cfg.Pulls.Start(ctx, ref)
		out[ref] = err
		if err != nil {
			log.FromContext(ctx).Error(err, "pull reader not created", "image", ref)
		} else {
			log.FromContext(ctx).Info("pull started", "image", ref, "readerPod", warm.PullPodName(r.cfg.NodeName, ref))
		}
	}
	return out
}

// finishPulls, once the status records the pulls that ended, reports them and deletes their readers and those of
// images the spec no longer lists.
func (r *Reconciler) finishPulls(ctx context.Context, nc *v1alpha1.NodeCache, p plan) error {
	r.pullFailures = p.pullFailures
	logger := log.FromContext(ctx)
	for _, end := range p.pulled {
		st := end.status
		if st.Phase == v1alpha1.ImagePresent {
			logger.Info("image pulled", "image", st.Ref, "pullSeconds", st.PullSeconds)
		} else {
			logger.Info("image pull failed", "image", st.Ref, "message", st.Message)
		}
		if r.cfg.Events == nil {
			continue
		}
		// The recorder folds Events of one kind on one object into a series that keeps the first one's message, so each
		// names its reader too.
		reader := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: r.cfg.Namespace,
			Name: cmp.Or(end.reader.Name, warm.PullPodName(r.cfg.NodeName, st.Ref)), UID: end.reader.UID}}
		if st.Phase == v1alpha1.ImagePresent {
			r.cfg.Events.Eventf(nc, reader, corev1.EventTypeNormal, "ImagePulled", "Pull",
				"Image %s is on the node, %ds after its pull reader was created", st.Ref, st.PullSeconds)
		} else {
			r.cfg.Events.Eventf(nc, reader, corev1.EventTypeWarning, "ImagePullFailed", "Pull", "Image %s: %s", st.Ref, st.Message)
		}
	}
	var errs []error
	for _, pl := range p.stopPulls {
		if err := r.cfg.Pulls.Stop(ctx, pl); err != nil {
			errs = append(errs, err)
			continue
		}
		logger.Info("deleted pull reader", "readerPod", pl.Name, "image", pl.Ref)
	}
	return errors.Join(errs...)
}
