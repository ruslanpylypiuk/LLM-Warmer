package placement

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// envelope is PLAN.md's scale envelope, converged: 1000 nodes in 4 pools, 200 caches of 50 per pool, and each node
// holding its pool's 50 revisions Ready, with its ready labels and every cache's status already written.
func envelope(tb testing.TB) world {
	const pools, nodesPerPool, cachesPerPool = 4, 250, 50
	var w world
	w.reserve = 20
	for p := range pools {
		pool := map[string]string{"pool": fmt.Sprintf("p%d", p)}
		var holds []held
		var names []string
		for c := range cachesPerPool {
			name := fmt.Sprintf("p%d-r%02d", p, c)
			w.caches = append(w.caches, cache("team-a", name, name, 4, pool))
			w.revs = append(w.revs, revision(name, 15*gb))
			holds = append(holds, ready(name))
			names = append(names, name)
		}
		// Every revision became Ready at once, so the first LabelCap by name carry labels.
		labels := labelled(pool, names[:LabelCap]...)
		for i := range nodesPerPool {
			n := fmt.Sprintf("p%d-n%03d", p, i)
			w.nodes = append(w.nodes, node(n, labels))
			w.ncs = append(w.ncs, nodeCache(n, 200*gb, holds...))
		}
	}
	for _, s := range w.plan().Statuses {
		i := slices.IndexFunc(w.caches, func(c v1alpha1.ModelCache) bool { return c.Name == s.Name })
		w.caches[i].Status.Nodes, w.caches[i].Status.ReadyAt = s.Nodes, s.ReadyAt
		w.caches[i].Status.Conditions = []metav1.Condition{s.Ready}
	}
	if ch := w.plan(); !reflect.DeepEqual(ch, Changes{}) {
		tb.Fatalf("the envelope is not converged: %+v", summarize(ch))
	}
	return w
}

// BenchmarkPlanEnvelope is one Plan over the converged envelope, which must write nothing.
func BenchmarkPlanEnvelope(b *testing.B) {
	w := envelope(b)
	for b.Loop() {
		if ch := Plan(v1alpha1.SourceMirror, w.reserve, w.imageWarm, w.nodes, w.caches, w.revs, w.ncs, t0); len(ch.NodeCaches)+len(ch.Labels)+len(ch.Untaint)+len(ch.Statuses) > 0 {
			b.Fatalf("a converged envelope got writes: %+v", summarize(ch))
		}
	}
}
