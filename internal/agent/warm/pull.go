package warm

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

const (
	// LabelImage marks a pull reader, with a hash of the image it pulls.
	LabelImage = "modelwarm.io/image"
	imageDir   = "/image"
	// readerSlack is how much longer than the pull deadline the kubelet lets a reader run. The agent fails the pull at
	// the deadline, while the reader still says why it waits: the kubelet's own deadline, for a reader whose agent is
	// gone, would end it with DeadlineExceeded first.
	readerSlack = time.Minute
)

// PullArgs are a pull reader's arguments, which the modelwarm-readers policy admits with an image volume and no others.
var PullArgs = []string{"warm", "--image=" + imageDir}

// PullPodName is the pull reader of ref on node, the same for every start, so a node runs one reader of an image at a
// time.
func PullPodName(node string, ref v1alpha1.ImageRef) string {
	return "mw-image-" + imageHash(ref) + "-" + nodeHash(node)
}

func imageHash(ref v1alpha1.ImageRef) string {
	sum := sha256.Sum256([]byte(ref))
	return hex.EncodeToString(sum[:6])
}

func nodeHash(node string) string {
	sum := sha256.Sum256([]byte(node))
	return hex.EncodeToString(sum[:4])
}

// Pull is a pull reader on this node, as the agent's cache shows it.
type Pull struct {
	Name string
	UID  types.UID
	// Ref is the image the reader mounts, empty for a pod of the label without an image volume.
	Ref     v1alpha1.ImageRef
	Created time.Time
	// StartedAt is when its container started, zero if it has not. The kubelet starts it only once it has pulled the
	// image, so a start proves the pull however the container ends.
	StartedAt time.Time
	// Ended is set once the reader has ended.
	Ended bool
	// Message is what the pod's status says of a reader that has not started: why it waits, or why it failed.
	Message  string
	Deleting bool
}

// Puller pulls images onto this node through pull readers: pods that mount an image as an image volume, so the kubelet
// pulls it with the node's credentials, and run the agent image's warm subcommand, which opens the volume and exits.
// Nothing from the image runs. A reader belongs to the node, not to an agent pod, so an agent that starts finds the
// readers an earlier one left.
type Puller struct {
	client client.Client
	// api reads from the API server a pod of a reader's name that the cache does not show.
	api client.Reader
	cfg Config
	// deadline is the pull deadline. The reader's activeDeadlineSeconds is readerSlack more, so a reader whose agent is
	// gone ends too.
	deadline time.Duration
}

// NewPuller returns a Puller whose readers run until deadline. c reads this node's readers from the cache that
// Config.PodCache limits, and writes them. api reads a pod by name from the API server.
func NewPuller(c client.Client, api client.Reader, cfg Config, deadline time.Duration) *Puller {
	return &Puller{client: c, api: api, cfg: cfg, deadline: deadline}
}

// List returns the pull readers on this node.
func (p *Puller) List(ctx context.Context) ([]Pull, error) {
	var pods corev1.PodList
	if err := p.client.List(ctx, &pods, client.InNamespace(p.cfg.Namespace), client.MatchingLabels(readerLabels), client.HasLabels{LabelImage}); err != nil {
		return nil, err
	}
	out := make([]Pull, 0, len(pods.Items))
	for i := range pods.Items {
		out = append(out, pullOf(&pods.Items[i]))
	}
	return out, nil
}

func pullOf(pod *corev1.Pod) Pull {
	pl := Pull{Name: pod.Name, UID: pod.UID, Created: pod.CreationTimestamp.Time, StartedAt: startedAt(pod),
		Ended: finished(pod), Deleting: !pod.DeletionTimestamp.IsZero()}
	if pl.StartedAt.IsZero() {
		pl.Message = why(pod)
	}
	if vs := pod.Spec.Volumes; len(vs) == 1 && vs[0].Image != nil {
		pl.Ref = v1alpha1.ImageRef(vs[0].Image.Reference)
	}
	return pl
}

// startedAt is when the reader's container started, running or ended since, and zero if it has not. A container the
// kubelet ended while it waited for the pull has no start, and one that failed to start has a start at the Unix epoch.
func startedAt(pod *corev1.Pod) time.Time {
	for _, s := range pod.Status.ContainerStatuses {
		var at metav1.Time
		switch {
		case s.State.Running != nil:
			at = s.State.Running.StartedAt
		case s.State.Terminated != nil:
			at = s.State.Terminated.StartedAt
		}
		if at.Unix() > 0 {
			return at.Time
		}
	}
	return time.Time{}
}

// why is what the status of a reader that has not started says of why. It is never empty, as a Failed image has a
// message. A container that waits says why the pull waits, which the pod's DeadlineExceeded would hide.
func why(pod *corev1.Pod) string {
	st := pod.Status
	for _, s := range st.ContainerStatuses {
		if w := s.State.Waiting; w != nil && w.Reason != "" && (st.Reason == "" || st.Reason == "DeadlineExceeded") {
			return reasoned(w.Reason, w.Message)
		}
	}
	if st.Reason != "" || strings.TrimSpace(st.Message) != "" {
		return reasoned(st.Reason, st.Message)
	}
	for _, s := range st.ContainerStatuses {
		if t := s.State.Terminated; t != nil {
			return cmp.Or(strings.TrimSpace(t.Message), fmt.Sprintf("%s, exit code %d", cmp.Or(t.Reason, "ended"), t.ExitCode))
		}
	}
	return "the reader has not started"
}

func reasoned(reason, message string) string {
	switch message = strings.TrimSpace(message); {
	case message == "":
		return reason
	case reason == "":
		return message
	}
	return reason + ": " + message
}

// Start creates the pull reader of ref. A pod of its name that exists already counts as started only if it is this
// node's reader of ref. Another pod of that name, made with a stolen token or by a hash collision, never shows in this
// node's cache, and the image would wait for it for good.
func (p *Puller) Start(ctx context.Context, ref v1alpha1.ImageRef) error {
	pod := p.pullPod(ref)
	err := p.client.Create(ctx, pod)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	var held corev1.Pod
	if err := p.api.Get(ctx, client.ObjectKeyFromObject(pod), &held); err != nil {
		return fmt.Errorf("read pod %s, which has the reader's name: %w", pod.Name, err)
	}
	if why := p.notReader(&held, ref); why != "" {
		return fmt.Errorf("pod %s has the reader's name, but %s", pod.Name, why)
	}
	return nil
}

// notReader says how pod differs from this node's pull reader of ref, and is empty when it does not.
func (p *Puller) notReader(pod *corev1.Pod, ref v1alpha1.ImageRef) string {
	switch {
	case pod.Spec.NodeName != p.cfg.NodeName:
		return fmt.Sprintf("runs on node %q", pod.Spec.NodeName)
	case !labels.SelectorFromSet(readerLabels).Matches(labels.Set(pod.Labels)) || pod.Labels[LabelImage] != imageHash(ref):
		return "lacks the pull reader's labels"
	case pullOf(pod).Ref != ref:
		return "mounts another image"
	}
	return ""
}

// Stop deletes the pull reader r, unless it is another pod of its name by now.
func (p *Puller) Stop(ctx context.Context, r Pull) error {
	pod := &corev1.Pod{}
	pod.Namespace, pod.Name = p.cfg.Namespace, r.Name
	return client.IgnoreNotFound(p.client.Delete(ctx, pod, client.Preconditions{UID: &r.UID}))
}

// pullPod mounts ref as an image volume, pulled only if the node does not have it.
func (p *Puller) pullPod(ref v1alpha1.ImageRef) *corev1.Pod {
	return p.cfg.readerPod(PullPodName(p.cfg.NodeName, ref), map[string]string{LabelImage: imageHash(ref)}, p.deadline+readerSlack, PullArgs, imageDir,
		corev1.Volume{Name: "image", VolumeSource: corev1.VolumeSource{
			Image: &corev1.ImageVolumeSource{Reference: string(ref), PullPolicy: corev1.PullIfNotPresent},
		}})
}
