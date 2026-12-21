package compile

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
)

// FieldManager owns, through server-side apply, spec.captures and spec.compileCaches of every NodeCache. Placement
// applies spec.revisions as its own manager, so neither apply removes the other's lists.
const FieldManager = "modelwarm-compile"

// nodeNameField is the pod field the API server lists a node's pods by.
const nodeNameField = "spec.nodeName"

// Reconciler applies decide's plan for one node. It only does I/O.
type Reconciler struct {
	// Client applies the NodeCache spec and patches pods' status.
	Client client.Client
	// APIReader reads the NodeCache and the pods from the API server. The informer's pods are trimmed of the container
	// specs and volumes that the pod key needs, and a pass must see its own last write: the entries it listed and the
	// results it recorded.
	APIReader client.Reader
	Timeout   time.Duration
	Now       func() time.Time
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("compile").
		For(&v1alpha1.NodeCache{}, builder.WithPredicates(nodeCacheChanged)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(podNode), builder.WithPredicates(podPending)).
		Complete(r)
}

// podNode maps a pod to its node's NodeCache. An update maps both copies of the pod, and the old copy of a binding has
// no node yet.
func podNode(_ context.Context, o client.Object) []reconcile.Request {
	node := o.(*corev1.Pod).Spec.NodeName
	if node == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: node}}}
}

// nodeCacheChanged passes a NodeCache update that decide reads: a new spec, an answer, or a tree's phase. The agent's
// other status writes, every 30 seconds, are dropped.
var nodeCacheChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	o, n := e.ObjectOld.(*v1alpha1.NodeCache), e.ObjectNew.(*v1alpha1.NodeCache)
	return o.Generation != n.Generation || !slices.Equal(o.Status.Captures, n.Status.Captures) ||
		!slices.Equal(o.Status.CompileCaches, n.Status.CompileCaches)
}}

// podPending passes the events of a pod with a compile cache volume on a node until its result is recorded, the update
// that records it, which lets the next pass drop its request, and its deletion.
var podPending = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return pending(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool { return pending(e.ObjectOld) || pending(e.ObjectNew) },
	DeleteFunc: func(e event.DeleteEvent) bool {
		p := e.Object.(*corev1.Pod)
		return p.Spec.NodeName != "" && compilekey.Volume(p) != nil
	},
	GenericFunc: func(event.GenericEvent) bool { return false },
}

func pending(o client.Object) bool {
	p := o.(*corev1.Pod)
	_, _, recorded := Recorded(p)
	return p.Spec.NodeName != "" && compilekey.Volume(p) != nil && !recorded
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// A node without a NodeCache has no opt-in, so its gated pods are refused once their containers are ready, and no
	// NodeCache is created.
	var nc *v1alpha1.NodeCache
	got := &v1alpha1.NodeCache{}
	switch err := r.APIReader.Get(ctx, req.NamespacedName, got); {
	case err == nil:
		nc = got
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, err
	}
	var list corev1.PodList
	if err := r.APIReader.List(ctx, &list, client.MatchingFields{nodeNameField: req.Name}, client.HasLabels{v1alpha1.RevisionLabel}); err != nil {
		return ctrl.Result{}, err
	}
	stored := map[types.UID]*corev1.Pod{}
	var pods []volumePod
	for i := range list.Items {
		if v, ok := view(&list.Items[i]); ok {
			pods = append(pods, v)
			stored[v.UID] = &list.Items[i]
		}
	}
	now := r.Now()
	p := decide(req.Name, nc, pods, r.Timeout, now)

	logger := log.FromContext(ctx)
	// The spec first: a result is recorded only once the entry it reports is listed. Most passes, on a pod's update,
	// change neither list, and write nothing.
	var applyErr error
	if nc != nil && !unchanged(nc.Spec, p) {
		if applyErr = r.Client.Apply(ctx, nodeCacheApply(nc.Name, p), client.FieldOwner(FieldManager), client.ForceOwnership); applyErr == nil {
			logChanges(logger, nc, p)
		}
	}
	errs := []error{applyErr}
	for _, rec := range p.records {
		if applyErr != nil && rec.AfterApply {
			continue
		}
		pod := stored[rec.UID]
		if err := r.record(ctx, pod, rec, now); err != nil {
			// On a conflict the pod changed after this pass read it. That update starts the next pass, which decides again.
			if !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				errs = append(errs, err)
			}
			continue
		}
		logger.Info("recorded compile cache result", "pod", pod.Namespace+"/"+pod.Name, "result", rec.Result, "message", rec.Message)
	}
	return ctrl.Result{RequeueAfter: p.requeueAfter}, errors.Join(errs...)
}

// record sets the pod's condition True with the result. The patch fails if the pod changed since this pass read it,
// so a result is never written twice, whichever replica or pass tries.
func (r *Reconciler) record(ctx context.Context, pod *corev1.Pod, rec record, now time.Time) error {
	patch := client.StrategicMergeFrom(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	cond := corev1.PodCondition{
		Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: rec.Result.Reason(), Message: rec.Message,
		LastTransitionTime: metav1.NewTime(now),
	}
	if i := slices.IndexFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool { return c.Type == cond.Type }); i >= 0 {
		pod.Status.Conditions[i] = cond
	} else {
		pod.Status.Conditions = append(pod.Status.Conditions, cond)
	}
	return r.Client.Status().Patch(ctx, pod, patch)
}

// view reads what decide needs of a stored pod, and false for a pod without a compile cache volume.
func view(pod *corev1.Pod) (volumePod, bool) {
	vol := compilekey.Volume(pod)
	if vol == nil {
		return volumePod{}, false
	}
	_, _, recorded := Recorded(pod)
	v := volumePod{
		UID: pod.UID, Namespace: pod.Namespace, Name: pod.Name, ServiceAccount: pod.Spec.ServiceAccountName,
		Gated: slices.ContainsFunc(pod.Spec.ReadinessGates, func(g corev1.PodReadinessGate) bool {
			return g.ConditionType == v1alpha1.CompileCacheGate
		}),
		Revision:  vol.CSI.VolumeAttributes[v1alpha1.CSIRevisionAttribute],
		VolumeKey: vol.CSI.VolumeAttributes[compilekey.Attribute],
		Recorded:  recorded,
	}
	if key, err := compilekey.PodKey(pod, ""); err == nil {
		v.Key = key.String()
	}
	var u *compilekey.Uncapturable
	switch err := compilekey.Capturable(pod, ""); {
	case errors.As(err, &u):
		v.NoCapture = u.Error()
	case err != nil:
		v.NoCapture = "NoEngine: " + err.Error()
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.ContainersReady && c.Status == corev1.ConditionTrue {
			v.ReadySince = c.LastTransitionTime.Time
		}
	}
	for _, s := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if s.RestartCount > 0 {
			v.Restarted = s.Name
			break
		}
	}
	if len(pod.Spec.EphemeralContainers) > 0 {
		v.Ephemeral = pod.Spec.EphemeralContainers[0].Name
	}
	return v, true
}

// unchanged reports whether p plans the two lists spec has.
func unchanged(spec v1alpha1.NodeCacheSpec, p plan) bool {
	return equality.Semantic.DeepEqual(spec.Captures, p.captures) && equality.Semantic.DeepEqual(spec.CompileCaches, p.entries)
}

// nodeCacheApply holds the two lists, whole: an empty list states that the compile reconciler lists nothing there, so
// what it listed before goes.
func nodeCacheApply(node string, p plan) runtime.ApplyConfiguration {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("NodeCache")
	u.SetName(node)
	u.Object["spec"] = map[string]any{"captures": toList(p.captures), "compileCaches": toList(p.entries)}
	return client.ApplyConfigurationFromUnstructured(u)
}

func toList[T any](items []T) []any {
	out := make([]any, 0, len(items))
	for i := range items {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&items[i])
		if err != nil {
			// The items are typed API structs, which always convert.
			panic(err)
		}
		out = append(out, m)
	}
	return out
}

func logChanges(logger logr.Logger, nc *v1alpha1.NodeCache, p plan) {
	had := map[string]bool{}
	for _, e := range nc.Spec.CompileCaches {
		had[e.Name] = true
	}
	for _, e := range p.entries {
		if !had[e.Name] {
			logger.Info("listed compile cache tree", "node", nc.Name, "tree", e.Name, "namespace", e.Namespace, "pod", e.CapturedFrom.Pod)
		}
		delete(had, e.Name)
	}
	for name := range had {
		logger.Info("removed compile cache entry", "node", nc.Name, "tree", name)
	}
	asked := map[types.UID]bool{}
	for _, c := range nc.Spec.Captures {
		asked[c.PodUID] = true
	}
	for _, c := range p.captures {
		if !asked[c.PodUID] {
			logger.Info("requested compile cache capture", "node", nc.Name, "pod", c.Namespace+"/"+string(c.PodUID))
		}
	}
}
