package placement

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// FieldManager owns, through server-side apply, every NodeCache spec's revisions and images, the ready labels on each
// Node, and status.nodes, status.readyAt and the Ready, CompileCache and Images conditions of each ModelCache. The modelcache
// reconciler applies the rest of that status under its own manager, so neither writer can overwrite the other's
// fields.
const FieldManager = "modelwarm-placement"

// everything is the one request every event maps to: Plan reads the whole cluster, so a burst of events collapses
// into one run.
var everything = reconcile.Request{NamespacedName: types.NamespacedName{Name: "placement"}}

// Reconciler applies Plan. It only does I/O; Plan makes every choice.
type Reconciler struct {
	Client client.Client
	// Source is where nodes fetch revisions from: Mirror when the controller mirrors, Origin otherwise.
	Source v1alpha1.FetchSource
	// DiskReservePercent is the share of each node's store filesystem, 0 to 100, that placement leaves free.
	DiskReservePercent int
	// ImageWarm lists the images of the caches that target a node in its NodeCache, for its agent to pull.
	ImageWarm bool
	// Writes is the most writes in flight at once, DefaultWrites when zero.
	Writes int
	Now    func() time.Time
}

// DefaultWrites is how many writes placement keeps in flight by default, from the scale test's sweep (docs/scale.md).
// More at once finish a reconcile's fixed writes sooner, but while caches fill, a shorter reconcile means more
// reconciles, each writing a state that changed less, and those writes slow the resolver's, which share the API server.
// From 16 on, filling 300 nodes took longer than one at a time.
const DefaultWrites = 4

// nodeChanged passes a Node update only when something Plan reads changed: its labels, taints, cordon, deletion, or
// whether its kubelet is Ready. The kubelet's heartbeats are dropped.
var nodeChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	o, n := e.ObjectOld.(*corev1.Node), e.ObjectNew.(*corev1.Node)
	return !maps.Equal(o.Labels, n.Labels) || !equality.Semantic.DeepEqual(o.Spec.Taints, n.Spec.Taints) ||
		!o.DeletionTimestamp.Equal(n.DeletionTimestamp) || o.Spec.Unschedulable != n.Spec.Unschedulable ||
		kubeletReady(o) != kubeletReady(n)
}}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	all := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{everything}
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("placement").
		Watches(&v1alpha1.ModelCache{}, all).
		Watches(&v1alpha1.ModelRevision{}, all).
		Watches(&v1alpha1.NodeCache{}, all).
		Watches(&corev1.Node{}, all, builder.WithPredicates(nodeChanged)).
		Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var nodes corev1.NodeList
	var caches v1alpha1.ModelCacheList
	var revs v1alpha1.ModelRevisionList
	var ncs v1alpha1.NodeCacheList
	// The lists share the informer cache's objects rather than copy them, so neither Plan nor the writes below may
	// change them.
	for _, l := range []client.ObjectList{&nodes, &caches, &revs, &ncs} {
		if err := r.Client.List(ctx, l, client.UnsafeDisableDeepCopy); err != nil {
			return ctrl.Result{}, err
		}
	}
	ch := Plan(r.Source, r.DiskReservePercent, r.ImageWarm, nodes.Items, caches.Items, revs.Items, ncs.Items, r.Now())

	// Every node's writes go before any status, so a cache says Ready only once its nodes' labels are sent.
	writes := nodeWrites(nodes.Items, ch)
	errs := r.each(ctx, len(writes), func(i int) error { return r.writeNode(ctx, writes[i]) })
	errs = append(errs, r.each(ctx, len(ch.Statuses), func(i int) error {
		ac, err := statusApply(ch.Statuses[i])
		if err == nil {
			err = r.Client.Status().Apply(ctx, ac, client.FieldOwner(FieldManager), client.ForceOwnership)
		}
		return client.IgnoreNotFound(err)
	})...)
	if err := ctx.Err(); err != nil {
		return ctrl.Result{}, err
	}
	if err := joinErrors(errs); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: ch.Recheck}, nil
}

// each runs f for 0 to n-1, at most r.Writes at once, and returns their errors. It starts none once ctx is done.
func (r *Reconciler) each(ctx context.Context, n int, f func(int) error) []error {
	errs := make([]error, n)
	var g errgroup.Group
	g.SetLimit(cmp.Or(r.Writes, DefaultWrites))
	for i := range n {
		g.Go(func() error {
			// Checked once a slot is free, which may be after ctx ends.
			if ctx.Err() == nil {
				errs[i] = f(i)
			}
			return nil
		})
	}
	_ = g.Wait()
	return errs
}

// errorsShown is the most errors one reconcile's error lists, so an API server that refuses every write does not make
// a log line of thousands.
const errorsShown = 5

func joinErrors(errs []error) error {
	errs = slices.DeleteFunc(errs, func(err error) bool { return err == nil })
	if len(errs) > errorsShown {
		errs = append(errs[:errorsShown], fmt.Errorf("and %d more errors", len(errs)-errorsShown))
	}
	return errors.Join(errs...)
}

// nodeWrite is what one reconcile writes to one node and its NodeCache, in the order writeNode sends it.
type nodeWrite struct {
	node *corev1.Node
	// labels are the ready labels the node should carry, nil when it carries them already.
	labels  map[string]string
	untaint bool
	spec    *NodeCacheSpec
}

func nodeWrites(nodes []corev1.Node, ch Changes) []*nodeWrite {
	byName := make(map[string]*nodeWrite, len(nodes))
	for i := range nodes {
		byName[nodes[i].Name] = &nodeWrite{node: &nodes[i]}
	}
	for _, l := range ch.Labels {
		byName[l.Node].labels = l.Labels
	}
	for _, name := range ch.Untaint {
		byName[name].untaint = true
	}
	for i := range ch.NodeCaches {
		byName[ch.NodeCaches[i].Node].spec = &ch.NodeCaches[i]
	}
	var out []*nodeWrite
	for _, w := range byName {
		if w.labels != nil || w.untaint || w.spec != nil {
			out = append(out, w)
		}
	}
	slices.SortFunc(out, func(a, b *nodeWrite) int { return cmp.Compare(a.node.Name, b.node.Name) })
	return out
}

// writeNode sends a node's labels, then removes its warming taint, then applies its NodeCache spec. Labels go before
// the spec, so a node stops advertising a revision before its agent deletes it. If the labels fail and the spec drops a
// revision the node still advertises, the spec waits for the next run, and with it the agent's delete.
func (r *Reconciler) writeNode(ctx context.Context, w *nodeWrite) error {
	logger := log.FromContext(ctx)
	name, spec := w.node.Name, w.spec
	var errs []error
	if w.labels != nil {
		ac := corev1ac.Node(name).WithLabels(w.labels)
		if err := r.Client.Apply(ctx, ac, client.FieldOwner(FieldManager), client.ForceOwnership); err != nil {
			if spec != nil && dropsAdvertised(*spec, w.node.Labels) {
				spec = nil
			}
			errs = append(errs, err)
		} else {
			logger.Info("set ready labels", "node", name, "labels", slices.Sorted(maps.Keys(w.labels)))
		}
	}
	if w.untaint {
		if err := r.untaint(ctx, name, w.node.Spec.Taints); err != nil {
			errs = append(errs, err)
		} else {
			logger.Info("removed warming taint", "node", name)
		}
	}
	if s := spec; s != nil {
		if err := r.Client.Apply(ctx, nodeCacheApply(*s), client.FieldOwner(FieldManager), client.ForceOwnership); err != nil {
			errs = append(errs, err)
		} else {
			names := make([]string, len(s.Revisions))
			for i, rev := range s.Revisions {
				names[i] = rev.Name
			}
			images := make([]v1alpha1.ImageRef, len(s.Images))
			for i, im := range s.Images {
				images[i] = im.Ref
			}
			logger.Info("set NodeCache revisions", "node", name, "revisions", names, "images", images)
		}
	}
	return errors.Join(errs...)
}

// dropsAdvertised says s leaves out a revision that labels, a node's, still advertise as ready.
func dropsAdvertised(s NodeCacheSpec, labels map[string]string) bool {
	for k := range ownLabels(labels) {
		if !slices.ContainsFunc(s.Revisions, func(r v1alpha1.NodeRevision) bool { return LabelPrefix+r.Name == k }) {
			return true
		}
	}
	return false
}

// untaint removes the warming taint. Taints are an atomic list, which server-side apply cannot edit one entry of,
// so this is a JSON patch that first tests the list is still the one Plan saw. If it changed, the patch fails and
// the next run decides again. The patch goes through a Node of its own, since the client writes the response into it.
func (r *Reconciler) untaint(ctx context.Context, node string, taints []corev1.Taint) error {
	keep := slices.DeleteFunc(slices.Clone(taints), isWarming)
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/spec/taints", "value": taints},
		{"op": "replace", "path": "/spec/taints", "value": keep},
	})
	if err != nil {
		return err
	}
	return r.Client.Patch(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}, client.RawPatch(types.JSONPatchType, patch))
}

func nodeCacheApply(s NodeCacheSpec) runtime.ApplyConfiguration {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("NodeCache")
	u.SetName(s.Node)
	// The NodeCache goes when its Node does.
	u.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: s.Node, UID: s.NodeUID}})
	// Applied with the revisions, so an annotation goes when its revision does.
	if len(s.Placed) > 0 {
		placed := make(map[string]string, len(s.Placed))
		for name, at := range s.Placed {
			placed[v1alpha1.PlacedAnnotationPrefix+name] = at.UTC().Format(time.RFC3339)
		}
		u.SetAnnotations(placed)
	}
	revs := make([]any, 0, len(s.Revisions))
	for _, rev := range s.Revisions {
		m := map[string]any{"name": rev.Name, "warm": string(rev.Warm), "source": string(rev.Source)}
		if len(rev.AuthorizedNamespaces) > 0 {
			m["authorizedNamespaces"] = toAny(rev.AuthorizedNamespaces)
		}
		if len(rev.CompileNamespaces) > 0 {
			m["compileNamespaces"] = toAny(rev.CompileNamespaces)
		}
		if rev.CredentialsSecret != "" {
			m["credentialsSecret"] = rev.CredentialsSecret
		}
		revs = append(revs, m)
	}
	// An empty list still states that placement owns no revision there, so the ones it placed before go.
	spec := map[string]any{"revisions": revs}
	// Left out when there is none, so that with image warming off a NodeCache is written as it was before. The images
	// placement listed before still go, as fields it no longer applies.
	if len(s.Images) > 0 {
		images := make([]any, len(s.Images))
		for i, im := range s.Images {
			images[i] = map[string]any{"ref": string(im.Ref), "placedAt": im.PlacedAt.UTC().Format(time.RFC3339)}
		}
		spec["images"] = images
	}
	u.Object["spec"] = spec
	return client.ApplyConfigurationFromUnstructured(u)
}

// statusApply carries only the status fields placement owns. A CompileCache or Images condition left out is removed.
func statusApply(s CacheStatus) (runtime.ApplyConfiguration, error) {
	var conds []any
	for _, c := range []*metav1.Condition{&s.Ready, s.CompileCache, s.Images} {
		if c == nil {
			continue
		}
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(c)
		if err != nil {
			return nil, err
		}
		conds = append(conds, m)
	}
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("ModelCache")
	u.SetNamespace(s.Namespace)
	u.SetName(s.Name)
	nodes := map[string]any{
		"desired":  int64(s.Nodes.Desired),
		"ready":    int64(s.Nodes.Ready),
		"fetching": int64(s.Nodes.Fetching),
		"failed":   int64(s.Nodes.Failed),
	}
	// Left out at 0, so the apply removes it once room returns, or the agent reports.
	if s.Nodes.NoRoom > 0 {
		nodes["noRoom"] = int64(s.Nodes.NoRoom)
	}
	if s.Nodes.Silent > 0 {
		nodes["silent"] = int64(s.Nodes.Silent)
	}
	st := map[string]any{"nodes": nodes, "conditions": conds}
	if s.ReadyAt != nil {
		st["readyAt"] = s.ReadyAt.ToUnstructured()
	}
	u.Object["status"] = st
	return client.ApplyConfigurationFromUnstructured(u), nil
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
