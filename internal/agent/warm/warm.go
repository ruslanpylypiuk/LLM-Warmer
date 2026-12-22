// Package warm reads a revision into the node's page cache when a pod mounts it. Linux charges page cache to the
// cgroup that first reads a file, so the agent, which has a memory limit, does not read the files itself. It starts a
// short-lived reader pod with no memory limit on its own node, and deletes the pod once it has finished. The pages
// stay cached after the pod exits, charged to the parent cgroup.
//
// Readers run in a namespace of their own, where the agent may create pods. They belong to the node, not to an agent
// pod: the agent watches every reader on its node, so it deletes the finished ones when it starts and as each
// finishes, including those a previous agent started. A reader whose agent is gone ends at its deadline.
//
// A pull reader is the same pod with an image volume in place of the revision: the kubelet pulls the image before
// the container starts, and the container only opens the volume. The NodeCache reconciler runs pull readers, through
// Puller.
package warm

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/csi"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const (
	// LabelRevision names the revision a reader pod warms.
	LabelRevision = "modelwarm.io/revision"
	// residentPercent is how much of a revision must be in the page cache already for a publish to start no reader.
	residentPercent = 95
	// readerDeadline bounds a reader that hangs on the disk. 140 GB at 345 MB/s takes 7 minutes.
	readerDeadline = time.Hour
	modelDir       = "/model"
)

var readerLabels = map[string]string{"app.kubernetes.io/name": "modelwarm-warm", "app.kubernetes.io/part-of": "modelwarm"}

// Config is how reader pods run.
type Config struct {
	NodeName string
	// Namespace holds the reader pods. The agent may create pods there, so it holds nothing else.
	Namespace string
	// Image is the agent image. A reader runs its "warm" subcommand.
	Image string
	// StoreDir is the store root as the agent sees it, and HostStoreDir the same directory on the node.
	StoreDir, HostStoreDir string
}

// PodCache limits the agent's pod cache to the readers on its node, in its namespace.
func (c Config) PodCache() cache.ByObject {
	return cache.ByObject{
		Namespaces: map[string]cache.Config{c.Namespace: {}},
		Label:      labels.SelectorFromSet(readerLabels),
		Field:      fields.OneTermEqualSelector("spec.nodeName", c.NodeName),
	}
}

// Store is the part of the node store a warm reads.
type Store interface {
	// Path returns the directory of a complete revision.
	Path(manifest.RevisionName) (string, error)
	// Resident reports how many bytes of a complete revision are in the page cache, and its total.
	Resident(manifest.RevisionName) (resident, total int64, err error)
}

// Result is what a reader writes to its termination log, for the agent to report.
type Result struct {
	Bytes   int64   `json:"bytes"`
	Seconds float64 `json:"seconds"`
}

// Warmer starts a reader pod when a pod mounts a revision, and reports and deletes each reader once it has finished.
type Warmer struct {
	ctx    context.Context
	client client.Client
	store  Store
	events events.EventRecorder
	// notify is called after a reader is deleted, so the agent reports the revision's new residentBytes, and after a
	// start that created none, so the agent removes what the start held back.
	notify func()
	cfg    Config
	log    logr.Logger
	starts sync.WaitGroup

	mu sync.Mutex
	// holds are the starts the cache does not show a reader for yet.
	holds map[*hold]struct{}
}

// hold keeps a revision for one start, from the publish that asked for it, until the start ends without a reader or
// the cache shows the reader it created. The cache shows a new pod only some time after the API server has it.
type hold struct {
	rev manifest.RevisionName
	// uid is the reader the start created, once it has.
	uid types.UID
}

// New returns a Warmer whose starts run until ctx ends. c reads this node's NodeCache and its reader pods, and
// writes the pods.
func New(ctx context.Context, c client.Client, st Store, rec events.EventRecorder, notify func(), cfg Config, log logr.Logger) *Warmer {
	return &Warmer{ctx: ctx, client: c, store: st, events: rec, notify: notify, cfg: cfg, log: log, holds: map[*hold]struct{}{}}
}

// PodName is the reader of rev on node. It is the same for every publish, so two publishes start one reader. A pod
// name is also its hostname, so it must fit a DNS label: a long revision name is hashed.
func PodName(node string, rev manifest.RevisionName) string {
	n := sha256.Sum256([]byte(node))
	if name := "mw-warm-" + rev.String() + "-" + hex.EncodeToString(n[:4]); len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(node + "/" + rev.String()))
	return "mw-warm-" + hex.EncodeToString(sum[:8])
}

// OnPublish starts a reader for rev, unless its NodeCache entry says warm: None, a reader of it runs already, or most
// of it is in the page cache already. It returns at once, holding rev until the start ends without a reader or the
// cache shows the one it created.
func (w *Warmer) OnPublish(_ context.Context, rev manifest.RevisionName, pod csi.PodInfo) {
	h := &hold{rev: rev}
	w.mu.Lock()
	w.holds[h] = struct{}{}
	w.mu.Unlock()
	w.starts.Go(func() {
		log := w.log.WithValues("revision", rev.String(), "pod", pod.Namespace+"/"+pod.Name)
		uid, err := w.start(log, rev)
		if err != nil {
			log.Error(err, "warm not started")
		}
		w.mu.Lock()
		h.uid = uid
		if uid == "" {
			delete(w.holds, h)
		}
		w.mu.Unlock()
		if uid == "" {
			w.notify()
		}
	})
}

// start returns the UID of the reader it created, or "" when it created none.
func (w *Warmer) start(log logr.Logger, rev manifest.RevisionName) (types.UID, error) {
	var nc v1alpha1.NodeCache
	if err := w.client.Get(w.ctx, client.ObjectKey{Name: w.cfg.NodeName}, &nc); err != nil {
		return "", err
	}
	switch i := slices.IndexFunc(nc.Spec.Revisions, func(r v1alpha1.NodeRevision) bool { return r.Name == rev.String() }); {
	case i < 0:
		log.Info("warm skipped", "reason", "not in the NodeCache spec")
		return "", nil
	case nc.Spec.Revisions[i].Warm == v1alpha1.WarmNone:
		log.Info("warm skipped", "reason", "warm is None")
		return "", nil
	}
	name := PodName(w.cfg.NodeName, rev)
	switch err := w.client.Get(w.ctx, client.ObjectKey{Namespace: w.cfg.Namespace, Name: name}, &corev1.Pod{}); {
	case err == nil:
		log.Info("warm skipped", "reason", "a reader runs", "readerPod", name)
		return "", nil
	case !apierrors.IsNotFound(err):
		return "", err
	}
	resident, total, err := w.store.Resident(rev)
	if err != nil {
		return "", err
	}
	if resident*100 >= total*residentPercent {
		log.Info("warm skipped", "reason", "resident", "residentBytes", resident, "bytes", total)
		return "", nil
	}
	dir, err := w.store.Path(rev)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(w.cfg.StoreDir, dir)
	if err != nil {
		return "", err
	}
	p := w.cfg.readerPod(name, map[string]string{LabelRevision: rev.String()}, readerDeadline,
		[]string{"warm", "--dir=" + modelDir, "--result-file=" + corev1.TerminationMessagePathDefault}, modelDir,
		corev1.Volume{Name: "model", VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{Path: filepath.Join(w.cfg.HostStoreDir, rel), Type: ptr.To(corev1.HostPathDirectory)},
		}})
	// A publish that raced this one created it first, and holds the revision for it.
	if err := w.client.Create(w.ctx, p); apierrors.IsAlreadyExists(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	log.Info("warm started", "readerPod", name, "residentBytes", resident, "bytes", total)
	return p.UID, nil
}

// readerPod runs the agent image's args on this node, with one volume mounted read-only at dir. It has no memory
// limit, so its reads are never reclaimed to fit one: they fill the page cache up to what the node holds.
func (c Config) readerPod(name string, l map[string]string, deadline time.Duration, args []string, dir string, v corev1.Volume) *corev1.Pod {
	l = maps.Clone(l)
	maps.Copy(l, readerLabels)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.Namespace, Labels: l},
		Spec: corev1.PodSpec{
			NodeName:                      c.NodeName,
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         ptr.To(int64(deadline.Seconds())),
			TerminationGracePeriodSeconds: ptr.To[int64](1),
			// It runs wherever a pod mounted the model, whatever that node's taints.
			Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				RunAsUser:      ptr.To[int64](65532),
				RunAsGroup:     ptr.To[int64](65532),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:  "warm",
				Image: c.Image,
				Args:  args,
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("32Mi"),
				}},
				VolumeMounts:             []corev1.VolumeMount{{Name: v.Name, MountPath: dir, ReadOnly: true}},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					ReadOnlyRootFilesystem:   ptr.To(true),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
			}},
			Volumes: []corev1.Volume{v},
		},
	}
}

// Readers counts the readers on this node that have not finished, by revision, and those that a start may create or
// created and the cache does not show yet. A finished one is deleted, and the agent notified, at once.
func (w *Warmer) Readers() (map[manifest.RevisionName]int32, error) {
	// Held across the list, so a hold Reconcile drops is either counted here or its reader is in the list.
	w.mu.Lock()
	defer w.mu.Unlock()
	var pods corev1.PodList
	if err := w.client.List(w.ctx, &pods, client.InNamespace(w.cfg.Namespace), client.MatchingLabels(readerLabels)); err != nil {
		return nil, err
	}
	out := map[manifest.RevisionName]int32{}
	for i := range pods.Items {
		rev, err := manifest.ParseRevisionName(pods.Items[i].Labels[LabelRevision])
		if err == nil && !finished(&pods.Items[i]) {
			out[rev]++
		}
	}
	// A revision has one reader at most, and the cache may show it already.
	for h := range w.holds {
		out[h.rev] = max(out[h.rev], 1)
	}
	return out, nil
}

func finished(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

func (w *Warmer) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("warm").For(&corev1.Pod{}).Complete(w)
}

// Reconcile deletes a finished reader, then reports it in a log line and an Event on the NodeCache.
func (w *Warmer) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var p corev1.Pod
	if err := w.client.Get(ctx, req.NamespacedName, &p); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	w.release(p.UID)
	if p.Labels[LabelRevision] == "" || !finished(&p) || !p.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	// Deleted before it is reported, so a reader is reported once even when a reconcile repeats.
	if err := w.client.Delete(ctx, &p, client.Preconditions{UID: &p.UID}); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	w.report(ctx, &p)
	w.notify()
	return ctrl.Result{}, nil
}

// release drops the hold on the reader uid, which the cache shows now.
func (w *Warmer) release(uid types.UID) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for h := range w.holds {
		if h.uid == uid {
			delete(w.holds, h)
		}
	}
}

func (w *Warmer) report(ctx context.Context, p *corev1.Pod) {
	rev := p.Labels[LabelRevision]
	kv := []any{"revision", rev, "readerPod", p.Name}
	var res Result
	var seconds float64
	if term := terminated(p); term != nil {
		seconds = term.FinishedAt.Sub(p.CreationTimestamp.Time).Seconds()
		if p.Status.Phase == corev1.PodSucceeded {
			_ = json.Unmarshal([]byte(term.Message), &res)
		}
	}
	kv = append(kv, "bytes", res.Bytes, "readSeconds", res.Seconds, "seconds", seconds)
	var resident, total int64
	if name, err := manifest.ParseRevisionName(rev); err == nil {
		resident, total, _ = w.store.Resident(name)
		kv = append(kv, "residentBytes", resident, "totalBytes", total)
	}

	var nc v1alpha1.NodeCache
	ncErr := w.client.Get(ctx, client.ObjectKey{Name: w.cfg.NodeName}, &nc)
	if p.Status.Phase == corev1.PodSucceeded {
		w.log.Info("warm finished", kv...)
		if ncErr == nil {
			w.events.Eventf(&nc, nil, corev1.EventTypeNormal, "Warmed", "Warm",
				"Read %s of revision %s into the page cache in %.1fs, %.0fs after the mount; %s of %s resident",
				gb(res.Bytes), rev, res.Seconds, seconds, gb(resident), gb(total))
		}
		return
	}
	why := cmp.Or(p.Status.Reason, p.Status.Message)
	if term := terminated(p); term != nil {
		why = cmp.Or(term.Message, term.Reason, why)
	}
	why = cmp.Or(why, "unknown")
	w.log.Info("warm failed", append(kv, "reason", why)...)
	if ncErr == nil {
		w.events.Eventf(&nc, nil, corev1.EventTypeWarning, "WarmFailed", "Warm", "Revision %s: %s", rev, why)
	}
}

func terminated(p *corev1.Pod) *corev1.ContainerStateTerminated {
	for _, s := range p.Status.ContainerStatuses {
		if s.State.Terminated != nil {
			return s.State.Terminated
		}
	}
	return nil
}

func gb(n int64) string { return fmt.Sprintf("%.2f GB", float64(n)/1e9) }
