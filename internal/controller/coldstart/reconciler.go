// Package coldstart reports how long each pod that uses a model took to become Ready, and where that time went. It does
// so once per pod: as an annotation on the pod, and in histograms per ModelCache.
package coldstart

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart/collect"
)

const (
	// maxAge is how long after its engine started a pod is still measured. An older one that is first seen now was Ready
	// while no controller ran. Its events are gone (the API server keeps them for an hour), and its Ready condition may
	// date from a readiness probe that failed and recovered, which would count days of serving as a cold start.
	maxAge = time.Hour
	// logTimeout bounds the one read of an engine's log.
	logTimeout = 15 * time.Second
)

// buckets are finest around 100 s, where a vLLM start with a warm model lands.
var buckets = []float64{1, 2, 5, 10, 20, 30, 45, 60, 75, 90, 100, 110, 120, 150, 180, 300, 600}

// breakdown is the annotation of a pod that was measured.
type breakdown struct {
	TotalSeconds float64                     `json:"totalSeconds"`
	PhaseSeconds map[coldstart.Phase]float64 `json:"phaseSeconds"`
	Notes        []string                    `json:"notes,omitempty"`
}

// skipped is the annotation of a pod that was not, so that it is not looked at again.
type skipped struct {
	Reason string `json:"skipped"`
}

// Reconciler writes each pod's breakdown. coldstart.Build does the arithmetic.
type Reconciler struct {
	client client.Client
	// kube reads events and logs, which are never cached.
	kube     kubernetes.Interface
	readLogs bool
	now      func() time.Time

	phases, total *prometheus.HistogramVec
}

// New returns a Reconciler with its histograms registered on reg. Without readLogs it never reads a pod's log, and
// breakdowns have no engine phases.
func New(c client.Client, kube kubernetes.Interface, readLogs bool, now func() time.Time, reg prometheus.Registerer) *Reconciler {
	return &Reconciler{
		client: c, kube: kube, readLogs: readLogs, now: now,
		phases: promauto.With(reg).NewHistogramVec(prometheus.HistogramOpts{
			Name:    "modelwarm_coldstart_phase_seconds",
			Help:    "Time each pod that uses a ModelCache spent in each phase of its start.",
			Buckets: buckets,
		}, []string{"phase", "namespace", "cache"}),
		total: promauto.With(reg).NewHistogramVec(prometheus.HistogramOpts{
			Name:    "modelwarm_coldstart_seconds",
			Help:    "Time from the creation of each pod that uses a ModelCache until it was Ready.",
			Buckets: buckets,
		}, []string{"namespace", "cache"}),
	}
}

// PodCache limits the controller's pod cache to the pods the webhook gave a model.
func PodCache() ctrlcache.ByObject {
	given, err := labels.NewRequirement(v1alpha1.RevisionLabel, selection.Exists, nil)
	if err != nil {
		panic(err)
	}
	return ctrlcache.ByObject{Label: labels.NewSelector().Add(*given)}
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("coldstart-series").
		For(&v1alpha1.ModelCache{}).
		Complete(reconcile.Func(r.syncSeries)); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("coldstart").
		For(&corev1.Pod{}).
		Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pod corev1.Pod
	if err := r.client.Get(ctx, req.NamespacedName, &pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	cache := pod.Annotations[v1alpha1.CacheAnnotation]
	if _, done := pod.Annotations[v1alpha1.ColdstartAnnotation]; done || cache == "" || !ready(&pod) {
		return ctrl.Result{}, nil
	}
	container, engine := coldstart.PickEngine(&pod, "")
	if why := unmeasurable(&pod, container, r.now()); why != "" {
		return ctrl.Result{}, r.skip(ctx, &pod, why)
	}
	in := coldstart.Input{Pod: pod, Container: container}
	var err error
	if in.Events, err = collect.Events(ctx, r.kube, &pod); err != nil {
		return ctrl.Result{}, err
	}
	var notes []string
	if engine != nil && r.readLogs {
		// Not retried: the Kubernetes phases are worth reporting without the engine's.
		if in.Logs, err = r.logs(ctx, &pod, container); err != nil {
			log.FromContext(ctx).Info("engine log not read", "container", container, "err", err.Error())
			notes = append(notes, "engine log not read")
		} else {
			in.Engine = engine
		}
	}
	tl, err := coldstart.Build(in)
	if err != nil {
		return ctrl.Result{}, r.skip(ctx, &pod, err.Error())
	}
	b := breakdown{TotalSeconds: seconds(tl.Total), PhaseSeconds: map[coldstart.Phase]float64{}, Notes: append(notes, tl.Notes...)}
	phases := map[coldstart.Phase]time.Duration{}
	for _, p := range tl.Phases {
		phases[p.Phase] += p.Duration
	}
	for p, d := range phases {
		b.PhaseSeconds[p] = seconds(d)
	}
	if err := r.annotate(ctx, &pod, b); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log.FromContext(ctx).Info("cold start", "cache", cache, "node", tl.Node, "totalSeconds", b.TotalSeconds, "phaseSeconds", b.PhaseSeconds)
	for p, s := range b.PhaseSeconds {
		r.phases.WithLabelValues(string(p), pod.Namespace, cache).Observe(s)
	}
	r.total.WithLabelValues(pod.Namespace, cache).Observe(b.TotalSeconds)
	// After observing, not before: the cache may be gone, and then so must be the series just made.
	return r.syncSeries(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: pod.Namespace, Name: cache}})
}

// syncSeries gives a ModelCache its series, all zero, so that a rate over them does not miss the first pod, and drops
// those of a deleted one.
func (r *Reconciler) syncSeries(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	err := r.client.Get(ctx, req.NamespacedName, &v1alpha1.ModelCache{})
	switch {
	case apierrors.IsNotFound(err):
		of := prometheus.Labels{"namespace": req.Namespace, "cache": req.Name}
		r.phases.DeletePartialMatch(of)
		r.total.DeletePartialMatch(of)
		return ctrl.Result{}, nil
	case err != nil:
		return ctrl.Result{}, err
	}
	for _, p := range coldstart.Phases {
		r.phases.WithLabelValues(string(p), req.Namespace, req.Name)
	}
	r.total.WithLabelValues(req.Namespace, req.Name)
	return ctrl.Result{}, nil
}

func (r *Reconciler) logs(ctx context.Context, pod *corev1.Pod, container string) ([]coldstart.LogLine, error) {
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	defer cancel()
	return collect.Logs(ctx, r.kube, pod, container)
}

func (r *Reconciler) skip(ctx context.Context, pod *corev1.Pod, why string) error {
	log.FromContext(ctx).Info("cold start not measured", "reason", why)
	return client.IgnoreNotFound(r.annotate(ctx, pod, skipped{Reason: why}))
}

// annotate goes through pods/status, which takes metadata but no spec: with patch on pods the controller could change
// any container's image. The patch fails if the pod changed since it was read, so a stale copy from the informer, from
// before the annotation, is never reported twice.
func (r *Reconciler) annotate(ctx context.Context, pod *corev1.Pod, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	metav1.SetMetaDataAnnotation(&pod.ObjectMeta, v1alpha1.ColdstartAnnotation, string(b))
	return r.client.Status().Patch(ctx, pod, patch)
}

func ready(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// unmeasurable says why the pod's timestamps no longer tell how it started, or "" when they do. After a restart,
// Kubernetes keeps only the last start, and the Ready condition may be a later one than the first.
func unmeasurable(pod *corev1.Pod, container string, now time.Time) string {
	for _, s := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if s.RestartCount > 0 {
			return fmt.Sprintf("container %s restarted", s.Name)
		}
		if s.Name == container && s.State.Running != nil && now.Sub(s.State.Running.StartedAt.Time) > maxAge {
			return fmt.Sprintf("first seen Ready more than %s after container %s started", maxAge, container)
		}
	}
	return ""
}

func seconds(d time.Duration) float64 { return d.Round(time.Millisecond).Seconds() }
