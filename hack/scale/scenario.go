package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/placement"
)

const kwokTaint = "kwok.x-k8s.io/node"

var allPhases = []string{
	"nodes", "initial", "steady", "restart", "newnode", "newcache",
	"wave-replace", "wave-replace-wide", "wave-0005-wide", "wave-0005-batched-wide", "wave-0005", "teardown", "initial-wide",
}

type harness struct {
	c       client.Client
	kube    kubernetes.Interface
	w       *world
	ag      *agents
	rec     *recorder
	ns      string
	system  string
	pools   int
	perPool int
	nodes   int
	out     string
	timeout time.Duration
	stall   time.Duration
	steady  time.Duration
	pad     bool
	// version is the version every cache has now, as each wave moves them all to the next.
	version int
}

type phaseRecord struct {
	Name    string         `json:"name"`
	Start   time.Time      `json:"start"`
	End     time.Time      `json:"end"`
	Seconds float64        `json:"seconds"`
	Outcome string         `json:"outcome"`
	Notes   map[string]any `json:"notes,omitempty"`
}

func runMain(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	h := &harness{}
	fs.IntVar(&h.nodes, "nodes", 100, "KWOK nodes, split evenly across the pools")
	fs.IntVar(&h.pools, "pools", 4, "node pools, each with its own caches")
	fs.IntVar(&h.perPool, "caches-per-pool", 50, "ModelCaches per pool, so revisions per node")
	fs.StringVar(&h.ns, "namespace", "scale", "namespace of the ModelCaches")
	fs.StringVar(&h.system, "system-namespace", "modelwarm-system", "the chart's namespace")
	fs.StringVar(&h.out, "out", "", "directory for the evidence")
	fs.DurationVar(&h.timeout, "timeout", 40*time.Minute, "longest wait for one phase")
	fs.DurationVar(&h.stall, "stall", 2*time.Minute, "a phase whose progress does not move for this long is stalled")
	fs.DurationVar(&h.steady, "steady", 5*time.Minute, "idle window once the caches have converged")
	fs.BoolVar(&h.pad, "pad-nodes", true, "give each node the labels and image list of a GPU node, so Node objects have a GPU node's size")
	fetch := fs.Duration("fetch", time.Second, "how long a simulated fetch takes")
	gets := fs.Bool("agent-gets", true, "each simulated agent reads the ModelRevisions of its spec by name, once each, as the real agent does")
	capacity := fs.Int64("capacity", 2_000_000_000_000, "each node's store size in bytes")
	tokenFile := fs.String("agent-token-file", "", "bearer token of the agents' service account")
	kindNode := fs.String("kind-node", "scale-control-plane", "the kind node's container, for its CRI stats and etcd's metrics")
	phases := fs.String("phases", strings.Join(allPhases, ","), "phases to run, in order")
	fs.Parse(args)
	if h.out == "" || *tokenFile == "" {
		return errors.New("--out and --agent-token-file are required")
	}
	if h.nodes%h.pools != 0 {
		return fmt.Errorf("--nodes %d is not a multiple of --pools %d", h.nodes, h.pools)
	}
	if err := os.MkdirAll(h.out, 0o755); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))

	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	cfg.UserAgent = "scale-harness"
	if h.c, err = client.New(cfg, client.Options{Scheme: s}); err != nil {
		return err
	}
	if h.kube, err = kubernetes.NewForConfig(cfg); err != nil {
		return err
	}
	ch, err := cache.New(cfg, cache.Options{Scheme: s})
	if err != nil {
		return err
	}
	if h.w, err = newWorld(ctx, ch, h.ns); err != nil {
		return err
	}
	go func() {
		if err := ch.Start(ctx); err != nil {
			slog.Error("harness cache", "err", err)
		}
	}()
	if !ch.WaitForCacheSync(ctx) {
		return errors.New("harness cache did not sync")
	}
	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	acfg := rest.AnonymousClientConfig(cfg)
	acfg.BearerToken, acfg.UserAgent, acfg.QPS, acfg.Burst = strings.TrimSpace(string(token)), "scale-agents", -1, -1
	ac, err := client.NewWithWatch(acfg, client.Options{Scheme: s})
	if err != nil {
		return err
	}
	h.ag = &agents{c: ac, fetch: *fetch, capacity: *capacity, gets: *gets, nodes: map[string]*agent{},
		lookup: func(name string) (int64, bool) { return h.w.size(ctx, name) }}
	h.rec = &recorder{out: h.out, kube: h.kube, node: *kindNode, system: h.system, w: h.w, ag: h.ag}
	meta, _ := json.Marshal(map[string]any{"nodes": h.nodes, "pools": h.pools, "caches_per_pool": h.perPool, "fetch_s": fetch.Seconds(),
		"agent_gets": *gets, "pad_nodes": h.pad, "capacity": *capacity, "steady_s": h.steady.Seconds(), "phases": *phases, "cpus": goruntime.NumCPU()})
	if err := os.WriteFile(filepath.Join(h.out, "meta.json"), meta, 0o644); err != nil {
		return err
	}
	h.rec.run(ctx)

	for _, name := range strings.Split(*phases, ",") {
		f := h.phaseFunc(name)
		if f == nil {
			return fmt.Errorf("unknown phase %q, want one of %s", name, strings.Join(allPhases, ","))
		}
		if err := h.phase(ctx, name, f); err != nil {
			return fmt.Errorf("phase %s: %w", name, err)
		}
	}
	return h.phase(ctx, "summary", h.summary)
}

func (h *harness) phaseFunc(name string) func(context.Context, *phaseRecord) error {
	switch name {
	case "nodes":
		return h.createNodes
	case "initial":
		return func(ctx context.Context, p *phaseRecord) error { return h.initial(ctx, p, 0) }
	case "initial-wide":
		return func(ctx context.Context, p *phaseRecord) error { return h.initial(ctx, p, -1) }
	case "steady":
		return func(ctx context.Context, p *phaseRecord) error {
			p.Notes["window_s"] = h.steady.Seconds()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(h.steady):
			}
			p.Outcome = "done"
			return nil
		}
	case "restart":
		return h.restart
	case "newnode":
		return h.newNodes
	case "newcache":
		return h.newCaches
	case "wave-replace":
		return func(ctx context.Context, p *phaseRecord) error { return h.waveReplace(ctx, p, 0) }
	case "wave-replace-wide":
		return func(ctx context.Context, p *phaseRecord) error { return h.waveReplace(ctx, p, -1) }
	case "wave-0005-wide":
		return func(ctx context.Context, p *phaseRecord) error { return h.wave0005(ctx, p, -1, h.perPool) }
	case "wave-0005":
		return func(ctx context.Context, p *phaseRecord) error { return h.wave0005(ctx, p, 0, h.perPool) }
	case "wave-0005-batched-wide":
		return func(ctx context.Context, p *phaseRecord) error {
			return h.wave0005(ctx, p, -1, placement.MaxRevisionsPerNode-h.perPool)
		}
	case "teardown":
		return h.teardown
	}
	return nil
}

func (h *harness) phase(ctx context.Context, name string, f func(context.Context, *phaseRecord) error) error {
	h.rec.snap(ctx, name+"-start")
	p := &phaseRecord{Name: name, Start: time.Now(), Notes: map[string]any{}}
	slog.Info("phase start", "phase", name)
	err := f(ctx, p)
	p.End = time.Now()
	p.Seconds = p.End.Sub(p.Start).Seconds()
	if err != nil {
		p.Outcome, p.Notes["error"] = "error", err.Error()
	}
	h.rec.snap(ctx, name+"-end")
	b, _ := json.Marshal(p)
	appendFile(filepath.Join(h.out, "phases.jsonl"), append(b, '\n'))
	slog.Info("phase end", "phase", name, "outcome", p.Outcome, "seconds", fmt.Sprintf("%.1f", p.Seconds), "notes", string(mustJSON(p.Notes)))
	return err
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func poolName(p int) string { return fmt.Sprintf("p%d", p) }

func nodeName(pool, i int) string { return fmt.Sprintf("p%d-n%04d", pool, i) }

func cacheName(pool, i, version int) string { return fmt.Sprintf("p%d-m%02d-v%d", pool, i, version) }

// node is a KWOK node: Node objects KWOK keeps Ready with no kubelet. A taint keeps every pod off it, and the pool
// label is what the caches select. With pad, it carries what makes a GPU node's object large: about 60 labels from
// node feature discovery and GPU feature discovery, and the image list the kubelet reports.
func (h *harness) node(name, pool string, warming bool) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"type": "kwok", "kubernetes.io/hostname": name, "kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64",
				"node.kubernetes.io/instance-type": "g6.2xlarge", poolLabel: pool,
			},
			Annotations: map[string]string{"kwok.x-k8s.io/node": "fake"},
		},
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: kwokTaint, Value: "fake", Effect: corev1.TaintEffectNoSchedule}}},
	}
	if warming {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: placement.WarmingTaint, Effect: corev1.TaintEffectNoSchedule})
	}
	if h.pad {
		for i := range 40 {
			n.Labels[fmt.Sprintf("feature.node.kubernetes.io/cpu-cpuid.feature%02d", i)] = "true"
		}
		for i := range 20 {
			n.Labels[fmt.Sprintf("nvidia.com/gfd.attribute%02d", i)] = "value-" + strconv.Itoa(i)
		}
		for i := range 25 {
			repo := fmt.Sprintf("registry.example.com/team/image-%02d", i)
			n.Status.Images = append(n.Status.Images, corev1.ContainerImage{
				Names:     []string{repo + "@sha256:" + strings.Repeat(fmt.Sprintf("%x", i%16), 64), repo + ":v1.2." + strconv.Itoa(i)},
				SizeBytes: int64(100_000_000 + i*37_000_000),
			})
		}
		n.Status.Capacity = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("32Gi"), corev1.ResourcePods: resource.MustParse("110")}
		n.Status.Allocatable = n.Status.Capacity
	}
	return n
}

// parallel runs f on each item, 32 at a time, and returns every error.
func parallel[T any](items []T, f func(T) error) error {
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
	for _, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := f(it); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// createNodes makes the fleet: nodes that were there before ModelWarm, so with no warming taint. Each gets its agent
// once it is Ready.
func (h *harness) createNodes(ctx context.Context, p *phaseRecord) error {
	var nodes []*corev1.Node
	var names []string
	for pool := range h.pools {
		for i := range h.nodes / h.pools {
			nodes = append(nodes, h.node(nodeName(pool, i), poolName(pool), false))
			names = append(names, nodeName(pool, i))
		}
	}
	if err := parallel(nodes, func(n *corev1.Node) error {
		err := h.c.Create(ctx, n)
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	p.Notes["created_s"] = time.Since(p.Start).Seconds()
	if err := h.until(ctx, func(s snapshot) bool { return h.readyNodes(s, names) == len(names) }); err != nil {
		return err
	}
	p.Notes["ready_s"] = time.Since(p.Start).Seconds()
	for _, n := range names {
		h.ag.start(ctx, n)
	}
	var sample corev1.Node
	if err := h.c.Get(ctx, client.ObjectKey{Name: names[0]}, &sample); err == nil {
		b, _ := json.Marshal(sample)
		p.Notes["node_json_bytes"] = len(b)
		p.Notes["node_labels"] = len(sample.Labels)
		p.Notes["node_images"] = len(sample.Status.Images)
	}
	p.Outcome = "done"
	return nil
}

func (h *harness) readyNodes(s snapshot, names []string) int {
	n := 0
	for _, name := range names {
		if node := s.nodes[name]; node != nil && slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		}) {
			n++
		}
	}
	return n
}

// until polls the informers every 250 ms until ok, or the timeout.
func (h *harness) until(ctx context.Context, ok func(snapshot) bool) error {
	deadline := time.Now().Add(h.timeout)
	for {
		s, err := h.w.snapshot(ctx)
		if err != nil {
			return err
		}
		if ok(s) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s", h.timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (h *harness) poolSize(s snapshot, pool string) int {
	n := 0
	for _, node := range s.nodes {
		if node.Labels[poolLabel] == pool {
			n++
		}
	}
	return n
}

type cacheRef struct{ pool, i, version, wave int }

// cache is one model per (pool, index), its own repo, at revision v<version>: a rollout is a second cache of the
// same repo at the next version. wave 0 leaves rollout.maxConcurrentNodes at its default.
func (h *harness) cache(r cacheRef) *v1alpha1.ModelCache {
	c := &v1alpha1.ModelCache{
		ObjectMeta: metav1.ObjectMeta{Namespace: h.ns, Name: cacheName(r.pool, r.i, r.version)},
		Spec: v1alpha1.ModelCacheSpec{
			Source:    v1alpha1.ModelSource{HuggingFace: &v1alpha1.HuggingFaceSource{Repo: fmt.Sprintf("scale/p%d-m%02d", r.pool, r.i), Revision: fmt.Sprintf("v%d", r.version)}},
			Placement: v1alpha1.Placement{NodeSelector: map[string]string{poolLabel: poolName(r.pool)}},
		},
	}
	if r.wave > 0 {
		c.Spec.Rollout.MaxConcurrentNodes = int32(r.wave)
	}
	return c
}

func (h *harness) create(ctx context.Context, refs []cacheRef, tr *tracker) error {
	return parallel(refs, func(r cacheRef) error {
		c := h.cache(r)
		tr.created(c.Name)
		return h.c.Create(ctx, c)
	})
}

func (h *harness) remove(ctx context.Context, names []string) error {
	return parallel(names, func(name string) error {
		err := h.c.Delete(ctx, &v1alpha1.ModelCache{ObjectMeta: metav1.ObjectMeta{Namespace: h.ns, Name: name}})
		return client.IgnoreNotFound(err)
	})
}

// refs are every pool's caches at version, with wave; -1 means the pool's size.
func (h *harness) refs(ctx context.Context, version, wave int) ([]cacheRef, error) {
	s, err := h.w.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	var out []cacheRef
	for pool := range h.pools {
		w := wave
		if w < 0 {
			w = h.poolSize(s, poolName(pool))
		}
		for i := range h.perPool {
			out = append(out, cacheRef{pool: pool, i: i, version: version, wave: w})
		}
	}
	return out, nil
}

func names(refs []cacheRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = cacheName(r.pool, r.i, r.version)
	}
	return out
}

func targetOf(refs []cacheRef) target {
	t := target{}
	for _, r := range refs {
		t[poolName(r.pool)] = append(t[poolName(r.pool)], cacheName(r.pool, r.i, r.version))
	}
	return t
}

func waveNote(refs []cacheRef) int {
	if len(refs) == 0 || refs[0].wave == 0 {
		return 4
	}
	return refs[0].wave
}

// initial places every cache on an empty fleet: version 1, or the version after a teardown.
func (h *harness) initial(ctx context.Context, p *phaseRecord, wave int) error {
	h.version++
	refs, err := h.refs(ctx, h.version, wave)
	if err != nil {
		return err
	}
	p.Notes["caches"], p.Notes["wave"] = len(refs), waveNote(refs)
	tr := newTracker()
	if err := h.create(ctx, refs, tr); err != nil {
		return err
	}
	p.Notes["created_s"] = time.Since(p.Start).Seconds()
	return h.await(ctx, p, targetOf(refs), nil, tr)
}

// await polls the informers every 250 ms until t holds, calling drive with each snapshot first. It ends there, at the
// timeout, or once the progress of t has not moved for h.stall, and puts the outcome in p.
func (h *harness) await(ctx context.Context, p *phaseRecord, t target, drive func(snapshot) error, tr *tracker) error {
	deadline := time.Now().Add(h.timeout)
	var last progress
	lastMove, lastLog, lastRow := time.Now(), time.Now(), time.Time{}
	for {
		s, err := h.w.snapshot(ctx)
		if err != nil {
			return err
		}
		now := time.Now()
		if tr != nil {
			tr.observe(s, now)
		}
		if drive != nil {
			if err := drive(s); err != nil {
				return err
			}
		}
		ok, why := s.converged(t)
		if ok {
			p.Outcome = "converged"
			p.Notes["converged_s"] = now.Sub(p.Start).Seconds()
			if tr != nil {
				tr.summarize(p)
			}
			return nil
		}
		pr := s.progress(t)
		pr.nodeWrites = int(h.w.nodeLabels.Load() + h.w.nodeTaints.Load())
		if pr != last {
			last, lastMove = pr, now
		}
		if now.Sub(lastRow) >= time.Second {
			appendFile(filepath.Join(h.out, "progress.csv"), fmt.Appendf(nil, "%.3f,%s,%d,%d,%d,%d,%d\n", float64(now.UnixMilli())/1000, p.Name, pr.ready, pr.others, pr.nodes, pr.specs, pr.reported))
			lastRow = now
		}
		if now.Sub(lastLog) > 10*time.Second {
			slog.Info("waiting", "phase", p.Name, "elapsed_s", int(now.Sub(p.Start).Seconds()), "progress", fmt.Sprintf("%+v", last), "first_gap", why)
			lastLog = now
		}
		switch {
		case now.Sub(lastMove) > h.stall:
			p.Outcome = "stalled"
			p.Notes["stalled_after_s"], p.Notes["stalled_on"], p.Notes["stalled_progress"] = now.Sub(p.Start).Seconds(), why, fmt.Sprintf("%+v", last)
			if tr != nil {
				tr.summarize(p)
			}
			return nil
		case now.After(deadline):
			p.Outcome = "timeout"
			p.Notes["timeout_on"] = why
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// progress is what moves while a phase converges: the ready nodes of the target's caches, the caches outside it,
// the pool nodes in their target state, the target revisions that node specs list and that agents report Ready, and
// the Node label and taint updates seen. The last three move while one long reconcile writes node after node, before
// any cache status changes.
type progress struct{ ready, others, nodes, specs, reported, nodeWrites int }

func (s snapshot) progress(t target) progress {
	var pr progress
	all := map[string]bool{}
	revs := map[string]map[string]bool{}
	for pool, names := range t {
		revs[pool] = map[string]bool{}
		for _, n := range names {
			all[n] = true
			if c := s.caches[n]; c != nil {
				pr.ready += int(c.Status.Nodes.Ready)
				if c.Status.ResolvedRevision != "" {
					revs[pool][c.Status.ResolvedRevision] = true
				}
			}
		}
	}
	for n := range s.caches {
		if !all[n] {
			pr.others++
		}
	}
	for _, n := range s.nodes {
		pool := n.Labels[poolLabel]
		if pool == "" {
			continue
		}
		if s.nodeConverged(n, revs[pool]) == "" {
			pr.nodes++
		}
		if nc := s.ncs[n.Name]; nc != nil {
			for _, r := range nc.Spec.Revisions {
				if revs[pool][r.Name] {
					pr.specs++
				}
			}
			for _, r := range nc.Status.Revisions {
				if revs[pool][r.Name] && r.Phase == v1alpha1.PhaseReady {
					pr.reported++
				}
			}
		}
	}
	return pr
}

// tracker times each cache from its create to its revision being resolved, to the first NodeCache spec that lists
// it, and to Ready on every node of its pool.
type tracker struct {
	mu      sync.Mutex
	made    map[string]time.Time
	resolve map[string]time.Time
	spec    map[string]time.Time
	ready   map[string]time.Time
}

func newTracker() *tracker {
	return &tracker{made: map[string]time.Time{}, resolve: map[string]time.Time{}, spec: map[string]time.Time{}, ready: map[string]time.Time{}}
}

func (tr *tracker) created(name string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.made[name] = time.Now()
}

func (tr *tracker) observe(s snapshot, now time.Time) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	listed := map[string]bool{}
	for _, nc := range s.ncs {
		for _, r := range nc.Spec.Revisions {
			listed[r.Name] = true
		}
	}
	pools := map[string]int{}
	for _, n := range s.nodes {
		pools[n.Labels[poolLabel]]++
	}
	for name := range tr.made {
		c := s.caches[name]
		if c == nil {
			continue
		}
		rev := c.Status.ResolvedRevision
		if _, ok := tr.resolve[name]; !ok && rev != "" {
			tr.resolve[name] = now
		}
		if _, ok := tr.spec[name]; !ok && rev != "" && listed[rev] {
			tr.spec[name] = now
		}
		if _, ok := tr.ready[name]; !ok && fullyReady(c, pools[c.Spec.Placement.NodeSelector[poolLabel]]) {
			tr.ready[name] = now
		}
	}
}

func (tr *tracker) summarize(p *phaseRecord) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for key, m := range map[string]map[string]time.Time{"to_resolved": tr.resolve, "to_first_spec": tr.spec, "to_ready": tr.ready} {
		var d []float64
		for name, at := range m {
			d = append(d, at.Sub(tr.made[name]).Seconds())
		}
		p.Notes[key] = spread(d, len(tr.made))
	}
}

// spread is the count, min, median, p90 and max of seconds, of n tracked.
func spread(d []float64, n int) map[string]any {
	if len(d) == 0 {
		return map[string]any{"n": 0, "of": n}
	}
	sort.Float64s(d)
	q := func(f float64) float64 { return d[min(len(d)-1, int(f*float64(len(d))))] }
	return map[string]any{"n": len(d), "of": n, "min": d[0], "p50": q(0.5), "p90": q(0.9), "max": d[len(d)-1]}
}

// waveReplace moves every cache to the next version in one apply: the new caches are created and the old deleted at
// once, as for nodes that cannot hold both versions.
func (h *harness) waveReplace(ctx context.Context, p *phaseRecord, wave int) error {
	old, err := h.refs(ctx, h.version, 0)
	if err != nil {
		return err
	}
	h.version++
	refs, err := h.refs(ctx, h.version, wave)
	if err != nil {
		return err
	}
	p.Notes["caches"], p.Notes["wave"], p.Notes["from"], p.Notes["to"] = len(refs), waveNote(refs), h.version-1, h.version
	tr := newTracker()
	errs := make(chan error, 2)
	go func() { errs <- h.create(ctx, refs, tr) }()
	go func() { errs <- h.remove(ctx, names(old)) }()
	if err := errors.Join(<-errs, <-errs); err != nil {
		return err
	}
	p.Notes["applied_s"] = time.Since(p.Start).Seconds()
	return h.await(ctx, p, targetOf(refs), nil, tr)
}

// wave0005 moves every cache to the next version as decision 0005's rollout does, with the harness as the user: it
// creates the new cache, waits until it is Ready on every node, then deletes the old one. At most batch caches of a
// pool are in flight. If that stalls, the user gives up waiting and deletes the old caches still left.
func (h *harness) wave0005(ctx context.Context, p *phaseRecord, wave, batch int) error {
	from := h.version
	h.version++
	refs, err := h.refs(ctx, h.version, wave)
	if err != nil {
		return err
	}
	p.Notes["caches"], p.Notes["wave"], p.Notes["batch_per_pool"], p.Notes["from"], p.Notes["to"] = len(refs), waveNote(refs), batch, from, h.version
	tr := newTracker()
	pending := map[int][]cacheRef{}
	for _, r := range refs {
		pending[r.pool] = append(pending[r.pool], r)
	}
	inflight := map[int][]cacheRef{}
	var deletedOld int
	drive := func(s snapshot) error {
		for pool := range h.pools {
			size := h.poolSize(s, poolName(pool))
			var keep []cacheRef
			for _, r := range inflight[pool] {
				if c := s.caches[cacheName(r.pool, r.i, r.version)]; c != nil && fullyReady(c, size) {
					if err := h.remove(ctx, []string{cacheName(r.pool, r.i, from)}); err != nil {
						return err
					}
					deletedOld++
					continue
				}
				keep = append(keep, r)
			}
			inflight[pool] = keep
			for len(inflight[pool]) < batch && len(pending[pool]) > 0 {
				r := pending[pool][0]
				pending[pool] = pending[pool][1:]
				if err := h.create(ctx, []cacheRef{r}, tr); err != nil {
					return err
				}
				inflight[pool] = append(inflight[pool], r)
			}
		}
		return nil
	}
	if err := h.await(ctx, p, targetOf(refs), drive, tr); err != nil || p.Outcome != "stalled" {
		p.Notes["old_deleted_after_ready"] = deletedOld
		return err
	}
	p.Notes["old_deleted_after_ready"] = deletedOld
	s, err := h.w.snapshot(ctx)
	if err != nil {
		return err
	}
	var noRoom, readyCaches, inFlight int
	for _, rs := range inflight {
		for _, r := range rs {
			inFlight++
			if c := s.caches[cacheName(r.pool, r.i, r.version)]; c != nil {
				noRoom += int(c.Status.Nodes.NoRoom)
				if ready(c) {
					readyCaches++
				}
			}
		}
	}
	p.Notes["stall"] = map[string]any{"in_flight": inFlight, "in_flight_ready": readyCaches, "in_flight_noRoom_sum": noRoom}
	// The user gives up on waiting: every old cache goes, and the rest of the new ones are created.
	var rest []cacheRef
	for _, rs := range pending {
		rest = append(rest, rs...)
	}
	var old []string
	for _, r := range refs {
		old = append(old, cacheName(r.pool, r.i, from))
	}
	if err := h.remove(ctx, old); err != nil {
		return err
	}
	if err := h.create(ctx, rest, tr); err != nil {
		return err
	}
	stalledAt := time.Since(p.Start).Seconds()
	p.Notes["gave_up_at_s"] = stalledAt
	sub := &phaseRecord{Name: p.Name, Start: time.Now(), Notes: map[string]any{}}
	if err := h.await(ctx, sub, targetOf(refs), nil, tr); err != nil {
		return err
	}
	p.Outcome = "stalled, then " + sub.Outcome + " once the old caches were deleted"
	p.Notes["after_giving_up"] = sub.Notes
	return nil
}

// teardown deletes every cache, and waits until no node lists a revision or carries a ready label.
func (h *harness) teardown(ctx context.Context, p *phaseRecord) error {
	refs, err := h.refs(ctx, h.version, 0)
	if err != nil {
		return err
	}
	if err := h.remove(ctx, names(refs)); err != nil {
		return err
	}
	t := target{}
	for pool := range h.pools {
		t[poolName(pool)] = nil
	}
	return h.await(ctx, p, t, nil, nil)
}

// newNodes adds one node per pool, with the warming taint, as an autoscaler adds a node, and times it to its
// NodeCache listing every revision of its pool, to its agent reporting them Ready, to its ready labels, and to the
// loss of its taint.
func (h *harness) newNodes(ctx context.Context, p *phaseRecord) error {
	s, err := h.w.snapshot(ctx)
	if err != nil {
		return err
	}
	var added []string
	made := map[string]time.Time{}
	for pool := range h.pools {
		name := nodeName(pool, h.poolSize(s, poolName(pool)))
		if err := h.c.Create(ctx, h.node(name, poolName(pool), true)); err != nil {
			return err
		}
		made[name] = time.Now()
		h.ag.start(ctx, name)
		added = append(added, name)
	}
	refs, err := h.refs(ctx, h.version, 0)
	if err != nil {
		return err
	}
	t := targetOf(refs)
	times := map[string]map[string]float64{}
	for _, n := range added {
		times[n] = map[string]float64{}
	}
	mark := func(node, what string) {
		if _, ok := times[node][what]; !ok {
			times[node][what] = time.Since(made[node]).Seconds()
		}
	}
	err = h.until(ctx, func(s snapshot) bool {
		done := 0
		for _, n := range added {
			node, nc := s.nodes[n], s.ncs[n]
			if node == nil {
				continue
			}
			want := map[string]bool{}
			for _, c := range t[node.Labels[poolLabel]] {
				if cc := s.caches[c]; cc != nil {
					want[cc.Status.ResolvedRevision] = true
				}
			}
			if nc != nil {
				var have []string
				for _, r := range nc.Spec.Revisions {
					have = append(have, r.Name)
				}
				if equalSet(have, want) {
					mark(n, "spec_complete_s")
				}
				if len(have) > 0 {
					mark(n, "nodecache_s")
				}
			}
			if !slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == placement.WarmingTaint }) {
				mark(n, "untainted_s")
			}
			if s.nodeConverged(node, want) == "" {
				mark(n, "converged_s")
				done++
			}
		}
		return done == len(added)
	})
	p.Notes["nodes"] = times
	if err != nil {
		p.Outcome = "timeout"
		return nil
	}
	all := &phaseRecord{Name: p.Name, Start: p.Start, Notes: map[string]any{}}
	if err := h.await(ctx, all, t, nil, nil); err != nil {
		return err
	}
	p.Outcome, p.Notes["all_converged_s"] = all.Outcome, all.Notes["converged_s"]
	return nil
}

// newCaches adds one cache per pool at the default wave, times each to its first NodeCache spec and to Ready, then
// deletes them and times their revisions leaving every spec.
func (h *harness) newCaches(ctx context.Context, p *phaseRecord) error {
	base, err := h.refs(ctx, h.version, 0)
	if err != nil {
		return err
	}
	var extra []cacheRef
	for pool := range h.pools {
		extra = append(extra, cacheRef{pool: pool, i: h.perPool, version: h.version})
	}
	tr := newTracker()
	if err := h.create(ctx, extra, tr); err != nil {
		return err
	}
	add := &phaseRecord{Name: p.Name, Start: p.Start, Notes: map[string]any{}}
	if err := h.await(ctx, add, targetOf(append(slices.Clone(base), extra...)), nil, tr); err != nil {
		return err
	}
	p.Notes["add"] = add.Notes
	start := time.Now()
	if err := h.remove(ctx, names(extra)); err != nil {
		return err
	}
	del := &phaseRecord{Name: p.Name, Start: start, Notes: map[string]any{}}
	if err := h.await(ctx, del, targetOf(base), nil, nil); err != nil {
		return err
	}
	p.Notes["remove"] = del.Notes
	p.Outcome = add.Outcome + "/" + del.Outcome
	return nil
}

// restart deletes both controller pods at once and times the new leader: to taking the lease, to its first
// placement reconcile, and from its container's start to that reconcile. The two minutes after it give the writes a
// restart makes, which the report counts.
func (h *harness) restart(ctx context.Context, p *phaseRecord) error {
	pods, err := h.rec.controllerPods(ctx)
	if err != nil {
		return err
	}
	p.Notes["memory_peak_before"] = h.rec.peaks(ctx)
	old := map[string]bool{}
	for _, pod := range pods {
		old[pod.Name] = true
		if b, err := h.kube.CoreV1().Pods(h.system).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx); err == nil {
			appendFile(filepath.Join(h.out, "controller-"+pod.Name+".log"), b)
		}
		if err := h.kube.CoreV1().Pods(h.system).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
			return err
		}
	}
	t0 := time.Now()
	var leader string
	var reconciled time.Time
	deadline := t0.Add(5 * time.Minute)
	for reconciled.IsZero() {
		if time.Now().After(deadline) {
			p.Outcome = "timeout"
			return nil
		}
		var lease coordinationv1.Lease
		if err := h.c.Get(ctx, client.ObjectKey{Namespace: h.system, Name: "modelwarm-controller"}, &lease); err == nil && lease.Spec.HolderIdentity != nil {
			holder, _, _ := strings.Cut(*lease.Spec.HolderIdentity, "_")
			if !old[holder] && leader == "" {
				leader = holder
				p.Notes["lease_taken_s"] = time.Since(t0).Seconds()
				p.Notes["leader"] = leader
			}
		}
		if leader != "" {
			if m, err := h.rec.podMetrics(ctx, leader); err == nil && metricSum(m, `controller_runtime_reconcile_total{controller="placement"`) > 0 {
				reconciled = time.Now()
				p.Notes["first_placement_reconcile_s"] = reconciled.Sub(t0).Seconds()
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	var pod corev1.Pod
	if err := h.c.Get(ctx, client.ObjectKey{Namespace: h.system, Name: leader}, &pod); err == nil {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Running != nil {
				started := cs.State.Running.StartedAt.Time
				p.Notes["leader_container_started_s"] = started.Sub(t0).Seconds()
				p.Notes["initial_sync_s"] = reconciled.Sub(started).Seconds()
			}
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Minute):
	}
	p.Outcome = "done"
	return nil
}

// metricSum adds the values of every sample whose line starts with prefix.
func metricSum(text []byte, prefix string) float64 {
	var sum float64
	for _, l := range strings.Split(string(text), "\n") {
		if strings.HasPrefix(l, prefix) {
			if i := strings.LastIndexByte(l, ' '); i > 0 {
				v, _ := strconv.ParseFloat(l[i+1:], 64)
				sum += v
			}
		}
	}
	return sum
}

// summary notes what the run cost outside the phases: the Hub calls, the agents' requests, and the controller pods'
// restarts and last termination reasons.
func (h *harness) summary(ctx context.Context, p *phaseRecord) error {
	if b, err := h.kube.CoreV1().RESTClient().Get().AbsPath("/api/v1/namespaces/scale-hub/services/hub:8080/proxy/calls").DoRaw(ctx); err == nil {
		p.Notes["hub_calls"] = strings.TrimSpace(string(b))
	}
	p.Notes["agents"] = h.ag.count()
	p.Notes["agent_status_writes"] = h.ag.writes.Load()
	p.Notes["agent_write_errors"] = h.ag.writeErrs.Load()
	p.Notes["agent_revision_gets"] = h.ag.revGets.Load()
	pods, err := h.rec.controllerPods(ctx)
	if err != nil {
		return err
	}
	var st []map[string]any
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			row := map[string]any{"pod": pod.Name, "restarts": cs.RestartCount}
			if t := cs.LastTerminationState.Terminated; t != nil {
				row["last_terminated"] = t.Reason
			}
			st = append(st, row)
		}
	}
	p.Notes["controller_pods"] = st
	p.Notes["memory_peak"] = h.rec.peaks(ctx)
	p.Outcome = "done"
	return nil
}
