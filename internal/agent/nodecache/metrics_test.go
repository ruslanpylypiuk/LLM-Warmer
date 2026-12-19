package nodecache

import (
	"maps"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
)

// metrics is what a scrape of the agent returns, by metric name and revision.
func (e *env) metrics() map[string]float64 {
	e.t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(e.r)
	mfs, err := reg.Gather()
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]float64{}
	for _, mf := range mfs {
		for _, m := range mf.Metric {
			key := strings.TrimPrefix(mf.GetName(), "modelwarm_")
			for _, l := range m.Label {
				key += " " + l.GetValue()
			}
			out[key] = m.GetCounter().GetValue() + m.GetGauge().GetValue()
		}
	}
	if out["store_free_bytes"] <= 0 {
		e.t.Errorf("store_free_bytes = %v, want the disk's free space", out["store_free_bytes"])
	}
	delete(out, "store_free_bytes")
	return out
}

func TestMetricsFollowTheStore(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	e := newEnv(t, rev)
	e.upload(m, weights)
	expect := func(when string, want map[string]float64) {
		t.Helper()
		if got := e.metrics(); !maps.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", when, got, want)
		}
	}
	expect("empty", map[string]float64{"fetch_bytes_total": 0, "verify_failures_total": 0})

	// A mirror object with the right size and the wrong bytes.
	loc, err := s3.ParseURI(testMirror)
	if err != nil {
		t.Fatal(err)
	}
	var big manifest.File
	for _, f := range m.Files() {
		if f.Path == "model.safetensors" {
			big = f
		}
	}
	e.srv.PutObject(loc.Key(big.Digest), make([]byte, big.Size))
	e.setSpec("hf-qwen")
	e.reconcile()
	if got := e.metrics()["verify_failures_total"]; got != 1 {
		t.Errorf("verify_failures_total = %v after a corrupt file, want 1", got)
	}

	e.upload(m, weights)
	before := e.metrics()["fetch_bytes_total"]
	e.now = e.now.Add(retryBase)
	e.reconcile()
	if got := e.metrics()["fetch_bytes_total"] - before; got < float64(big.Size) || got > float64(m.Size()) {
		t.Errorf("the retry read %v bytes, want at least the corrupt file's %d and at most the revision's %d", got, big.Size, m.Size())
	}
	total := e.metrics()["fetch_bytes_total"]

	name, _ := manifest.ParseRevisionName("hf-qwen")
	e.inUse = func() map[manifest.RevisionName]int32 { return map[manifest.RevisionName]int32{name: 2} }
	nc := e.nodeCache()
	nc.Status.Revisions[0].FetchSeconds = 42
	if err := e.c.Status().Update(t.Context(), nc); err != nil {
		t.Fatal(err)
	}
	e.r.fetcher.cancel(name) // forgets the fetch, as an agent restart does, so its duration comes from the status
	e.reconcile()
	expect("mounted by two pods", map[string]float64{"fetch_bytes_total": total, "verify_failures_total": 1,
		"mounts hf-qwen": 2, "fetch_duration_seconds hf-qwen": 42})

	e.inUse = nil
	e.setSpec()
	e.reconcile()
	expect("left the node", map[string]float64{"fetch_bytes_total": total, "verify_failures_total": 1})
}
