package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// progressInterval is the real agent's: while a fetch runs it writes its status at most this often.
const progressInterval = 5 * time.Second

// agents plays the agent of every node. Each node has its own NodeCache watch, with the field selector the real
// agent's cache uses, and its own client calls, all sent through one connection pool under the agents' service
// account. A revision new in the spec is Fetching at once, reports its bytes every progressInterval, and is Ready
// fetch later. One that leaves the spec leaves the status. While any fetch runs a node writes at most once per
// progressInterval, as the real agent does.
type agents struct {
	c        client.WithWatch
	fetch    time.Duration
	capacity int64
	// gets makes each node read the ModelRevisions of its spec by name, once each, as the real agent does. Without it,
	// sizes come from lookup and cost no request.
	gets   bool
	lookup func(name string) (int64, bool)

	writes, writeErrs, revGets atomic.Int64
	mu                         sync.Mutex
	nodes                      map[string]*agent
}

type row struct {
	st      v1alpha1.NodeRevisionStatus
	started time.Time
	gen     int
}

type agent struct {
	*agents
	node string

	mu        sync.Mutex
	latest    *v1alpha1.NodeCache
	spec      []string
	rows      map[string]*row
	size      map[string]int64
	gen       int
	written   []byte
	lastWrite time.Time
	timer     *time.Timer
}

func (a *agents) start(ctx context.Context, node string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nodes[node] != nil {
		return
	}
	g := &agent{agents: a, node: node, rows: map[string]*row{}, size: map[string]int64{}}
	a.nodes[node] = g
	sel := "metadata.name=" + node
	lw := &toolscache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			o.FieldSelector = sel
			var l v1alpha1.NodeCacheList
			err := a.c.List(ctx, &l, &client.ListOptions{Raw: &o})
			return &l, err
		},
		WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			o.FieldSelector = sel
			return a.c.Watch(ctx, &v1alpha1.NodeCacheList{}, &client.ListOptions{Raw: &o})
		},
	}
	inf := toolscache.NewSharedIndexInformer(lw, &v1alpha1.NodeCache{}, 0, toolscache.Indexers{})
	on := func(obj any) {
		if nc, ok := obj.(*v1alpha1.NodeCache); ok {
			g.sync(ctx, nc)
		}
	}
	if _, err := inf.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    on,
		UpdateFunc: func(_, obj any) { on(obj) },
		DeleteFunc: func(any) { g.reset() },
	}); err != nil {
		slog.Error("agent handler", "node", node, "err", err)
		return
	}
	go inf.RunWithContext(ctx)
}

func (a *agents) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.nodes)
}

func (g *agent) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.latest, g.spec, g.rows, g.written = nil, nil, map[string]*row{}, nil
}

// learnSize finds a revision's size once per node, by a GET as the real agent does, and keeps it in g.size. It
// reports false while the ModelRevision cannot be read.
func (g *agent) learnSize(ctx context.Context, name string) bool {
	g.mu.Lock()
	_, ok := g.size[name]
	g.mu.Unlock()
	if ok {
		return true
	}
	var s int64
	if g.gets {
		var rev v1alpha1.ModelRevision
		g.revGets.Add(1)
		if err := g.c.Get(ctx, types.NamespacedName{Name: name}, &rev); err != nil {
			slog.Warn("agent get revision", "node", g.node, "revision", name, "err", err)
			return false
		}
		for _, f := range rev.Spec.Files {
			s += f.Size
		}
	} else if s, ok = g.lookup(name); !ok {
		return false
	}
	g.mu.Lock()
	g.size[name] = s
	g.mu.Unlock()
	return true
}

func (g *agent) sync(ctx context.Context, nc *v1alpha1.NodeCache) {
	names := make([]string, 0, len(nc.Spec.Revisions))
	missing := false
	for _, r := range nc.Spec.Revisions {
		names = append(names, r.Name)
		if !g.learnSize(ctx, r.Name) {
			missing = true
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.latest, g.spec = nc, names
	now := time.Now()
	for _, name := range names {
		if _, ok := g.rows[name]; ok {
			continue
		}
		if _, ok := g.size[name]; !ok {
			g.rows[name] = &row{st: v1alpha1.NodeRevisionStatus{Name: name, Phase: v1alpha1.PhasePending, Message: "waiting for its ModelRevision"}}
			continue
		}
		g.startFetch(ctx, name, now)
	}
	for name, r := range g.rows {
		if !slices.Contains(names, name) {
			delete(g.rows, name)
		} else if r.st.Phase == v1alpha1.PhasePending {
			if _, ok := g.size[name]; ok {
				g.startFetch(ctx, name, now)
			}
		}
	}
	if missing {
		time.AfterFunc(time.Second, func() {
			g.mu.Lock()
			nc := g.latest
			g.mu.Unlock()
			if nc != nil {
				g.sync(ctx, nc)
			}
		})
	}
	g.flushLocked(ctx)
}

func (g *agent) startFetch(ctx context.Context, name string, now time.Time) {
	g.gen++
	gen := g.gen
	g.rows[name] = &row{st: v1alpha1.NodeRevisionStatus{Name: name, Phase: v1alpha1.PhaseFetching}, started: now, gen: gen}
	time.AfterFunc(g.fetch, func() { g.done(ctx, name, gen) })
}

func (g *agent) done(ctx context.Context, name string, gen int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.rows[name]
	if r == nil || r.gen != gen || r.st.Phase != v1alpha1.PhaseFetching {
		return
	}
	at := metav1.NewTime(time.Now()).Rfc3339Copy()
	r.st = v1alpha1.NodeRevisionStatus{Name: name, Phase: v1alpha1.PhaseReady, Bytes: g.size[name], VerifiedAt: &at, FetchSeconds: int32(math.Round(g.fetch.Seconds()))}
	g.flushLocked(ctx)
}

// status is what the agent reports now: the spec's rows in spec order, and the disk, where each revision it holds or
// fetches takes its whole size, as the real store preallocates each file.
func (g *agent) status(now time.Time) (map[string]any, bool) {
	revs := make([]v1alpha1.NodeRevisionStatus, 0, len(g.spec))
	var used, reserved int64
	running := false
	for _, name := range g.spec {
		r := g.rows[name]
		if r == nil {
			continue
		}
		st := r.st
		if st.Phase == v1alpha1.PhaseFetching {
			running = true
			st.Bytes = int64(float64(g.size[name]) * min(0.99, now.Sub(r.started).Seconds()/max(g.fetch.Seconds(), 0.001)))
			reserved += g.size[name] - st.Bytes
		}
		if st.Phase != v1alpha1.PhasePending {
			used += g.size[name]
		}
		revs = append(revs, st)
	}
	out := map[string]any{"capacityBytes": g.capacity, "freeBytes": g.capacity - used, "reservedBytes": nil, "revisions": revs}
	if reserved > 0 {
		out["reservedBytes"] = reserved
	}
	return out, running
}

func (g *agent) flushLocked(ctx context.Context) {
	if g.latest == nil {
		return
	}
	now := time.Now()
	st, running := g.status(now)
	body, err := json.Marshal(map[string]any{"status": st})
	if err != nil {
		slog.Error("agent status", "node", g.node, "err", err)
		return
	}
	if string(body) == string(g.written) {
		return
	}
	if wait := g.lastWrite.Add(progressInterval).Sub(now); running && wait > 0 {
		g.later(ctx, wait)
		return
	}
	nc := &v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: g.node}}
	g.writes.Add(1)
	if err := g.c.Status().Patch(ctx, nc, client.RawPatch(types.MergePatchType, body)); err != nil {
		g.writeErrs.Add(1)
		if ctx.Err() == nil {
			slog.Warn("agent status write", "node", g.node, "err", err)
			g.later(ctx, time.Second)
		}
		return
	}
	g.written, g.lastWrite = body, now
	if running {
		g.later(ctx, progressInterval)
	}
}

// later flushes again after wait, once: a flush already waiting covers this one.
func (g *agent) later(ctx context.Context, wait time.Duration) {
	if g.timer != nil {
		return
	}
	g.timer = time.AfterFunc(wait, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.timer = nil
		g.flushLocked(ctx)
	})
}
