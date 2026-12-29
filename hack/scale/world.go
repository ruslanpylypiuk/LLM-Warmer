package main

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/placement"
)

const poolLabel = "scale.modelwarm.io/pool"

// world is the harness's own view of the cluster, through informers, which the checks read. It also counts the Node
// events one Node watcher receives.
type world struct {
	cache cache.Cache
	ns    string
	// Node update events, by what changed: ModelWarm's labels, the taints, or anything else, such as KWOK's heartbeat.
	nodeAdds, nodeDeletes, nodeLabels, nodeTaints, nodeOther atomic.Int64
}

func newWorld(ctx context.Context, c cache.Cache, ns string) (*world, error) {
	w := &world{cache: c, ns: ns}
	inf, err := c.GetInformer(ctx, &corev1.Node{})
	if err != nil {
		return nil, err
	}
	if _, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { w.nodeAdds.Add(1) },
		UpdateFunc: func(o, n any) {
			a, b := o.(*corev1.Node), n.(*corev1.Node)
			switch {
			case !maps.Equal(ownLabels(a.Labels), ownLabels(b.Labels)):
				w.nodeLabels.Add(1)
			case !equality.Semantic.DeepEqual(a.Spec.Taints, b.Spec.Taints):
				w.nodeTaints.Add(1)
			default:
				w.nodeOther.Add(1)
			}
		},
		DeleteFunc: func(any) { w.nodeDeletes.Add(1) },
	}); err != nil {
		return nil, err
	}
	for _, o := range []client.Object{&v1alpha1.NodeCache{}, &v1alpha1.ModelCache{}, &v1alpha1.ModelRevision{}} {
		if _, err := c.GetInformer(ctx, o); err != nil {
			return nil, err
		}
	}
	return w, nil
}

func ownLabels(l map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range l {
		if strings.HasPrefix(k, placement.LabelPrefix) {
			out[k] = v
		}
	}
	return out
}

// snapshot is one read of the informers. Its objects are the cache's own and must not be changed.
type snapshot struct {
	nodes  map[string]*corev1.Node
	ncs    map[string]*v1alpha1.NodeCache
	caches map[string]*v1alpha1.ModelCache
	sizes  map[string]int64
}

func (w *world) snapshot(ctx context.Context) (snapshot, error) {
	var nodes corev1.NodeList
	var ncs v1alpha1.NodeCacheList
	var caches v1alpha1.ModelCacheList
	var revs v1alpha1.ModelRevisionList
	for _, l := range []client.ObjectList{&nodes, &ncs, &revs} {
		if err := w.cache.List(ctx, l, client.UnsafeDisableDeepCopy); err != nil {
			return snapshot{}, err
		}
	}
	if err := w.cache.List(ctx, &caches, client.InNamespace(w.ns), client.UnsafeDisableDeepCopy); err != nil {
		return snapshot{}, err
	}
	s := snapshot{nodes: map[string]*corev1.Node{}, ncs: map[string]*v1alpha1.NodeCache{}, caches: map[string]*v1alpha1.ModelCache{}, sizes: map[string]int64{}}
	for i := range nodes.Items {
		s.nodes[nodes.Items[i].Name] = &nodes.Items[i]
	}
	for i := range ncs.Items {
		s.ncs[ncs.Items[i].Name] = &ncs.Items[i]
	}
	for i := range caches.Items {
		s.caches[caches.Items[i].Name] = &caches.Items[i]
	}
	for _, r := range revs.Items {
		for _, f := range r.Spec.Files {
			s.sizes[r.Name] += f.Size
		}
	}
	return s, nil
}

func (w *world) size(ctx context.Context, name string) (int64, bool) {
	var r v1alpha1.ModelRevision
	if err := w.cache.Get(ctx, client.ObjectKey{Name: name}, &r); err != nil {
		return 0, false
	}
	var s int64
	for _, f := range r.Spec.Files {
		s += f.Size
	}
	return s, true
}

func ready(c *v1alpha1.ModelCache) bool {
	return meta.IsStatusConditionTrue(c.Status.Conditions, placement.ConditionReady)
}

// fullyReady says the cache is Ready on every node of a pool of n, and no node lacks room for it.
func fullyReady(c *v1alpha1.ModelCache, n int) bool {
	s := c.Status.Nodes
	return ready(c) && s.Desired == int32(n) && s.Ready == int32(n) && s.NoRoom == 0 && s.Silent == 0
}

// target is a converged state: each pool's caches, by name, and nothing else in the namespace.
type target map[string][]string

// converged says whether the cluster is in t: every cache of t is Ready on every node of its pool and no other cache
// exists; every pool node lists exactly its pool's revisions, all Ready; each carries the ready labels Plan gives,
// the first placement.LabelCap Ready by verifiedAt then name; and no pool node has the warming taint. Otherwise it
// says what is missing first.
func (s snapshot) converged(t target) (bool, string) {
	pools := map[string][]*corev1.Node{}
	for _, n := range s.nodes {
		if p := n.Labels[poolLabel]; p != "" {
			pools[p] = append(pools[p], n)
		}
	}
	revs := map[string]map[string]bool{}
	all := map[string]bool{}
	for pool, names := range t {
		revs[pool] = map[string]bool{}
		for _, name := range names {
			c := s.caches[name]
			switch {
			case c == nil:
				return false, fmt.Sprintf("cache %s does not exist", name)
			case !fullyReady(c, len(pools[pool])):
				return false, fmt.Sprintf("cache %s: %+v", name, c.Status.Nodes)
			}
			revs[pool][c.Status.ResolvedRevision] = true
			all[name] = true
		}
	}
	for name := range s.caches {
		if !all[name] {
			return false, fmt.Sprintf("cache %s still exists", name)
		}
	}
	for pool, nodes := range pools {
		for _, n := range nodes {
			if why := s.nodeConverged(n, revs[pool]); why != "" {
				return false, why
			}
		}
	}
	return true, ""
}

func (s snapshot) nodeConverged(n *corev1.Node, want map[string]bool) string {
	if slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == placement.WarmingTaint }) {
		return fmt.Sprintf("node %s has the warming taint", n.Name)
	}
	nc := s.ncs[n.Name]
	var have []string
	if nc != nil {
		for _, r := range nc.Spec.Revisions {
			have = append(have, r.Name)
		}
	}
	if !equalSet(have, want) {
		return fmt.Sprintf("node %s lists %d revisions, want %d", n.Name, len(have), len(want))
	}
	var rows []v1alpha1.NodeRevisionStatus
	if nc != nil {
		for _, r := range nc.Status.Revisions {
			if want[r.Name] {
				if r.Phase != v1alpha1.PhaseReady {
					return fmt.Sprintf("node %s has %s %s", n.Name, r.Name, r.Phase)
				}
				rows = append(rows, r)
			}
		}
	}
	if len(rows) != len(want) {
		return fmt.Sprintf("node %s reports %d of %d revisions", n.Name, len(rows), len(want))
	}
	if l := expectedLabels(rows); !maps.Equal(l, ownLabels(n.Labels)) {
		return fmt.Sprintf("node %s has %d ready labels, want %d", n.Name, len(ownLabels(n.Labels)), len(l))
	}
	return ""
}

func equalSet(have []string, want map[string]bool) bool {
	if len(have) != len(want) {
		return false
	}
	for _, h := range have {
		if !want[h] {
			return false
		}
	}
	return true
}

// expectedLabels is placement's rule, restated so the check does not trust the code under test: the first
// placement.LabelCap Ready revisions by verifiedAt, then name.
func expectedLabels(rows []v1alpha1.NodeRevisionStatus) map[string]string {
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b v1alpha1.NodeRevisionStatus) int {
		return cmp.Or(compareTime(a.VerifiedAt, b.VerifiedAt), cmp.Compare(a.Name, b.Name))
	})
	out := map[string]string{}
	for _, r := range rows[:min(len(rows), placement.LabelCap)] {
		out[placement.LabelPrefix+r.Name] = placement.LabelValue
	}
	return out
}

// compareTime orders times oldest first, with a missing time last.
func compareTime(a, b *metav1.Time) int {
	switch {
	case a == nil || b == nil:
		return cmp.Compare(btoi(a == nil), btoi(b == nil))
	default:
		return a.Compare(b.Time)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
