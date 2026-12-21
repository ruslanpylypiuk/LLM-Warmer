// Package coldstart reports how long each pod that uses a model took to become Ready, and where that time went. It does
// so once per pod: as an annotation on the pod, and in histograms per ModelCache.
package coldstart

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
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
	"sigs.k8s.io/controller-runtime/pkg/builder"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart/collect"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/compile"
)

const (
	// maxAge is how long after its engine started a pod is still measured. An older one that is first seen now was Ready
	// while no controller ran. Its events are gone (the API server keeps them for an hour), and its Ready condition may
	// date from a readiness probe that failed and recovered, which would count days of serving as a cold start.
	maxAge = time.Hour
	// readTimeout bounds the reads of a pod's events and of its engine's log, each.
	readTimeout = 15 * time.Second
)

// buckets are finest around 100 s, where a vLLM start with a warm model lands.
var buckets = []float64{0.1, 1, 2, 5, 10, 20, 30, 45, 60, 75, 90, 100, 110, 120, 150, 180, 300, 600}

// breakdown is the annotation of a pod that was measured.
type breakdown struct {
	TotalSeconds float64                     `json:"totalSeconds"`
	PhaseSeconds map[coldstart.Phase]float64 `json:"phaseSeconds"`
	Notes        []string                    `json:"notes,omitempty"`
	CompileCache *compileOutcome             `json:"compileCache,omitempty"`
}

// skipped is the annotation of a pod that was not, so that it is not looked at again.
type skipped struct {
	Reason       string          `json:"skipped"`
	CompileCache *compileOutcome `json:"compileCache,omitempty"`
}

// compileOutcome is what became of the pod's compile cache volume, as the compile reconciler recorded it in the pod's
// condition. Only a pod with the volume has one.
type compileOutcome struct {
	Result  compile.Result `json:"result"`
	Message string         `json:"message,omitempty"`
}

// compileOutcomeOf is nil for a pod without the volume, and for a reason the compile reconciler never writes, which only
// a hand-written condition has, so that it makes no series.
func compileOutcomeOf(pod *corev1.Pod) *compileOutcome {
	r, msg, ok := compile.Recorded(pod)
	if !ok || compilekey.Volume(pod) == nil || !slices.Contains(compile.Results, r) {
		return nil
	}
	return &compileOutcome{Result: r, Message: msg}
}

// Reconciler writes each pod's breakdown. coldstart.Build does the arithmetic.
type Reconciler struct {
	client client.Client
	// kube reads events and logs, which are never cached.
	kube     kubernetes.Interface
	readLogs bool
	now      func() time.Time

	// series is held from looking up a cache until its series are written or dropped. Without it, a pod reported while its
	// cache is deleted could bring the series back for good.
	series        sync.Mutex
	phases, total *prometheus.HistogramVec
	compileStarts *prometheus.CounterVec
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
		compileStarts: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
			Name: "modelwarm_compile_cache_starts_total",
			Help: "Pods with a compile cache volume that became Ready, by what became of the volume: hit, stale, captured, miss, refused, timeout or skipped.",
		}, []string{"namespace", "cache", "result"}),
	}
}

// PodCache limits the controller's pod cache to the pods the webhook gave a model.
func PodCache() ctrlcache.ByObject {
	given, err := labels.NewRequirement(v1alpha1.RevisionLabel, selection.Exists, nil)
	if err != nil {
		panic(err)
	}
	return ctrlcache.ByObject{Label: labels.NewSelector().Add(*given), Transform: trim}
}

// trim keeps what a report reads of a pod. Every managed pod in the cluster is cached, and most of a pod is not read.
func trim(o any) (any, error) {
	p, ok := o.(*corev1.Pod)
	if !ok {
		return o, nil // a tombstone
	}
	out := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name, UID: p.UID, ResourceVersion: p.ResourceVersion, CreationTimestamp: p.CreationTimestamp},
		Spec:       corev1.PodSpec{NodeName: p.Spec.NodeName},
		Status: corev1.PodStatus{Conditions: p.Status.Conditions,
			InitContainerStatuses: p.Status.InitContainerStatuses, ContainerStatuses: p.Status.ContainerStatuses},
	}
	for _, k := range []string{v1alpha1.CacheAnnotation, v1alpha1.ColdstartAnnotation} {
		if v, ok := p.Annotations[k]; ok {
			metav1.SetMetaDataAnnotation(&out.ObjectMeta, k, v)
		}
	}
	for _, c := range p.Spec.Containers {
		out.Spec.Containers = append(out.Spec.Containers, corev1.Container{Name: c.Name, Image: c.Image})
	}
	// The compile reconciler's watch maps a pod with the volume to its node.
	if v := compilekey.Volume(p); v != nil {
		out.Spec.Volumes = []corev1.Volume{*v}
	}
	return out, nil
}

// due reports whether pod still needs a report and can have one. A pod with a compile cache volume also waits for its
// compile cache result. A gated pod has it before it is Ready, and the compile reconciler records the result of a pod
// without the gate when its containers are ready, which can be after.
func due(o client.Object) bool {
	pod := o.(*corev1.Pod)
	a := pod.Annotations
	_, done := a[v1alpha1.ColdstartAnnotation]
	_, ready := coldstart.ReadyAt(pod)
	_, _, recorded := compile.Recorded(pod)
	return !done && ready && a[v1alpha1.CacheAnnotation] != "" && (compilekey.Volume(pod) == nil || recorded)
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
		For(&corev1.Pod{}, builder.WithPredicates(predicate.NewPredicateFuncs(due))).
		Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pod corev1.Pod
	if err := r.client.Get(ctx, req.NamespacedName, &pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !due(&pod) {
		return ctrl.Result{}, nil
	}
	cache := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Annotations[v1alpha1.CacheAnnotation]}
	compiled := compileOutcomeOf(&pod)
	container, engine := coldstart.PickEngine(&pod, "")
	if why := unmeasurable(&pod, container, r.now()); why != "" {
		return ctrl.Result{}, r.skip(ctx, &pod, cache, why, compiled)
	}
	in := coldstart.Input{Pod: pod, Container: container}
	var err error
	if in.Events, err = r.events(ctx, &pod); err != nil {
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
		return ctrl.Result{}, r.skip(ctx, &pod, cache, err.Error(), compiled)
	}
	b := breakdown{TotalSeconds: seconds(tl.Total), PhaseSeconds: map[coldstart.Phase]float64{}, Notes: append(notes, tl.Notes...),
		CompileCache: compiled}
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
	log.FromContext(ctx).Info("cold start", "cache", cache.Name, "node", tl.Node, "totalSeconds", b.TotalSeconds, "phaseSeconds", b.PhaseSeconds)
	return ctrl.Result{}, r.observe(ctx, cache, &b, compiled)
}

// observe adds a measured pod's breakdown b, and the result of its compile cache volume, to the cache's series.
func (r *Reconciler) observe(ctx context.Context, cache types.NamespacedName, b *breakdown, compiled *compileOutcome) error {
	r.series.Lock()
	defer r.series.Unlock()
	if err := r.client.Get(ctx, cache, &v1alpha1.ModelCache{}); err != nil {
		return client.IgnoreNotFound(err)
	}
	if compiled != nil {
		r.compileStarts.WithLabelValues(cache.Namespace, cache.Name, string(compiled.Result)).Inc()
	}
	if b == nil {
		return nil
	}
	seconds := maps.Clone(b.PhaseSeconds)
	if slices.ContainsFunc(coldstart.MarkerPhases, func(p coldstart.Phase) bool { _, ok := seconds[p]; return ok }) {
		// A phase most pods skip, such as a download, would otherwise show the median of the few that had it.
		for _, p := range coldstart.EnginePhases {
			seconds[p] += 0
		}
	}
	for p, s := range seconds {
		r.phases.WithLabelValues(string(p), cache.Namespace, cache.Name).Observe(s)
	}
	r.total.WithLabelValues(cache.Namespace, cache.Name).Observe(b.TotalSeconds)
	return nil
}

// syncSeries gives a ModelCache its series, all zero, so that a rate over them does not miss the first pod, and drops
// those of a deleted one.
func (r *Reconciler) syncSeries(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.series.Lock()
	defer r.series.Unlock()
	var cache v1alpha1.ModelCache
	err := r.client.Get(ctx, req.NamespacedName, &cache)
	switch {
	case apierrors.IsNotFound(err):
		of := prometheus.Labels{"namespace": req.Namespace, "cache": req.Name}
		r.phases.DeletePartialMatch(of)
		r.total.DeletePartialMatch(of)
		r.compileStarts.DeletePartialMatch(of)
		return ctrl.Result{}, nil
	case err != nil:
		return ctrl.Result{}, err
	}
	for _, p := range coldstart.Phases {
		r.phases.WithLabelValues(string(p), req.Namespace, req.Name)
	}
	r.total.WithLabelValues(req.Namespace, req.Name)
	if cache.Spec.CompileCache == v1alpha1.CompileCacheCapture {
		for _, res := range compile.Results {
			r.compileStarts.WithLabelValues(req.Namespace, req.Name, string(res))
		}
	}
	return ctrl.Result{}, nil
}

func (r *Reconciler) events(ctx context.Context, pod *corev1.Pod) ([]corev1.Event, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	return collect.Events(ctx, r.kube, pod)
}

func (r *Reconciler) logs(ctx context.Context, pod *corev1.Pod, container string) ([]coldstart.LogLine, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	return collect.Logs(ctx, r.kube, pod, container)
}

func (r *Reconciler) skip(ctx context.Context, pod *corev1.Pod, cache types.NamespacedName, why string, compiled *compileOutcome) error {
	log.FromContext(ctx).Info("cold start not measured", "reason", why)
	if err := r.annotate(ctx, pod, skipped{Reason: why, CompileCache: compiled}); err != nil {
		return client.IgnoreNotFound(err)
	}
	return r.observe(ctx, cache, nil, compiled)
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
