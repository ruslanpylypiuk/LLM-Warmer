package placement

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/expfmt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// The time to ready is the first one: a node that joins later makes the cache not Ready and then Ready again, which
// must not turn minutes into days. A node with no room for the model is NoRoom, and one whose agent never reported is
// Silent. A deleted cache leaves no series.
func TestMetricsFollowTheCache(t *testing.T) {
	g1, g2, g3, g4 := node("g1", gpu), node("g2", nil), node("g3", nil), node("g4", nil)
	c := cache("team-a", "qwen", "r1", 4, gpu)
	c.CreationTimestamp = metav1.NewTime(t0.Add(-90 * time.Second))
	rev := revision("r1", gb, "team-a")
	full := nodeCache("g3", 0)
	unheard := written(nodeCache("g4", -1), t0)
	e := newEnv(t, &g1, &g2, &g3, &g4, &c, &rev, &full, &unheard)
	now := t0
	e.r.Now = func() time.Time { return now }

	expect := func(when string, want ...string) {
		t.Helper()
		b, err := testutil.CollectAndFormat(Collector{Reader: e.c}, expfmt.TypeTextPlain,
			"modelwarm_cache_nodes", "modelwarm_cache_time_to_ready_seconds")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for l := range strings.Lines(string(b)) {
			// Zeros are left out, to keep the table short.
			if l = strings.TrimSpace(l); !strings.HasPrefix(l, "#") && !strings.HasSuffix(l, " 0") {
				got = append(got, l)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", when, got, want)
		}
	}
	nodes := func(phase, n string) string {
		return `modelwarm_cache_nodes{cache="qwen",namespace="team-a",phase="` + phase + `"} ` + n
	}
	const ready = `modelwarm_cache_time_to_ready_seconds{cache="qwen",namespace="team-a"} 90`

	e.reconcile()
	expect("placed, nothing fetched", nodes("Pending", "1"))

	e.agentReports("g1", v1alpha1.PhaseReady, "r1")
	e.reconcile()
	expect("ready", nodes("Ready", "1"), ready)

	join := func(name string) {
		t.Helper()
		n := e.node(name)
		n.Labels = gpu
		if err := e.c.Update(e.ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	join("g2")
	now = t0.Add(72 * time.Hour)
	e.reconcile()
	e.agentReports("g2", v1alpha1.PhaseFetching, "r1")
	e.reconcile()
	expect("a second node fetches", nodes("Fetching", "1"), nodes("Ready", "1"), ready)

	e.agentReports("g2", v1alpha1.PhaseReady, "r1")
	e.reconcile()
	expect("ready again", nodes("Ready", "2"), ready)

	join("g3")
	e.reconcile()
	expect("a full node joins", nodes("NoRoom", "1"), nodes("Ready", "2"), ready)

	join("g4")
	e.reconcile()
	expect("a node whose agent never reported joins", nodes("NoRoom", "1"), nodes("Ready", "2"), nodes("Silent", "1"), ready)

	if err := e.c.Delete(e.ctx, &c); err != nil {
		t.Fatal(err)
	}
	expect("deleted")
}
