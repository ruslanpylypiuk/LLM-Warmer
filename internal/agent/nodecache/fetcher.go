package nodecache

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

// fetcher runs one goroutine per revision being fetched, so a large revision never holds up a small one and a
// revision dropped from the spec is cancelled alone. Reconcile never waits on a fetch: it starts and cancels them and
// reads snapshots, and each fetch's end wakes it through notify.
//
// Ownership: the fetcher owns the map, each goroutine owns its fetch's progress counters, and a fetch's result is
// written once, under mu, when its goroutine ends. Range reads of all fetches share one pool of slots, so the node
// makes at most `workers` reads at a time however many revisions fetch.
type fetcher struct {
	ctx   context.Context
	store *store.Store
	// open returns where a job reads.
	open    func(context.Context, job) (source.Source, error)
	workers int
	slots   chan struct{}
	notify  func()
	now     func() time.Time
	log     logr.Logger
	wg      sync.WaitGroup

	fetchedBytes, verifyFailures prometheus.Counter

	mu      sync.Mutex
	fetches map[manifest.RevisionName]*fetch
}

type fetch struct {
	cancel  context.CancelFunc
	started time.Time
	// fromMirror is set when the fetch reads the regional mirror, and clear when it reads the origin.
	fromMirror bool
	done       atomic.Int64
	// read counts the bytes read from the source, which is less than done when a fetch resumes.
	read atomic.Int64

	// Written under fetcher.mu.
	running  bool
	ended    time.Time
	err      error
	failures int
}

func newFetcher(ctx context.Context, st *store.Store, open func(context.Context, job) (source.Source, error), workers int, notify func(), now func() time.Time, log logr.Logger) *fetcher {
	return &fetcher{
		ctx: ctx, store: st, open: open, workers: workers, slots: make(chan struct{}, workers),
		notify: notify, now: now, log: log, fetches: map[manifest.RevisionName]*fetch{},
		fetchedBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "modelwarm_fetch_bytes_total",
			Help: "Bytes of model files read from Hugging Face or the mirror.",
		}),
		verifyFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "modelwarm_verify_failures_total",
			Help: "Fetches that failed because a file did not match its digest.",
		}),
	}
}

// start fetches j unless a fetch of it is running.
func (f *fetcher) start(j job) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prev := f.fetches[j.name]
	if prev != nil && prev.running {
		return
	}
	ctx, cancel := context.WithCancel(f.ctx)
	fe := &fetch{cancel: cancel, started: f.now(), fromMirror: j.mirror != nil, running: true}
	if prev != nil {
		fe.failures = prev.failures
	}
	f.fetches[j.name] = fe
	f.wg.Add(1)
	go f.run(ctx, j, fe)
}

func (f *fetcher) run(ctx context.Context, j job, fe *fetch) {
	defer f.wg.Done()
	src, err := f.open(ctx, j)
	if err == nil {
		err = f.store.Ensure(ctx, j.name, j.manifest, slotSource{src: src, slots: f.slots, read: &fe.read, total: f.fetchedBytes}, store.EnsureOptions{
			Workers:  f.workers,
			Progress: func(done, _ int64) { fe.done.Store(done) },
		})
	}
	if errors.Is(err, store.ErrDigestMismatch) {
		f.verifyFailures.Inc()
	}
	cancelled := err != nil && ctx.Err() != nil
	f.mu.Lock()
	fe.running, fe.ended = false, f.now()
	switch {
	case cancelled:
	case err != nil:
		fe.err = err
		fe.failures++
	default:
		fe.failures = 0
	}
	elapsed, read, failures := fe.ended.Sub(fe.started), fe.read.Load(), fe.failures
	f.mu.Unlock()
	fe.cancel()

	log := f.log.WithValues("revision", j.name.String(), "from", j.from(), "readBytes", read,
		"seconds", elapsed.Seconds(), "readMBps", float64(read)/1e6/max(elapsed.Seconds(), 1e-3))
	switch {
	case cancelled:
		log.Info("fetch cancelled")
	case err != nil:
		log.Error(err, "fetch failed", "failures", failures)
	default:
		log.Info("fetch complete", "bytes", j.manifest.Size())
	}
	f.notify()
}

// cancel stops a running fetch of rev, or forgets a finished one.
func (f *fetcher) cancel(rev manifest.RevisionName) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fe := f.fetches[rev]
	switch {
	case fe == nil:
	case fe.running:
		fe.cancel()
	default:
		delete(f.fetches, rev)
	}
}

func (f *fetcher) snapshot() map[manifest.RevisionName]fetchState {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[manifest.RevisionName]fetchState, len(f.fetches))
	for name, fe := range f.fetches {
		out[name] = fetchState{running: fe.running, fromMirror: fe.fromMirror, done: fe.done.Load(), started: fe.started, ended: fe.ended, err: fe.err, failures: fe.failures}
	}
	return out
}

// wait returns once every fetch goroutine has ended.
func (f *fetcher) wait() { f.wg.Wait() }

// slotSource holds one of the node's read slots from Open until the body is closed, and counts the bytes read.
type slotSource struct {
	src   source.Source
	slots chan struct{}
	read  *atomic.Int64
	total prometheus.Counter
}

func (s slotSource) Open(ctx context.Context, f manifest.File, off, n int64) (io.ReadCloser, error) {
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	r, err := s.src.Open(ctx, f, off, n)
	if err != nil {
		<-s.slots
		return nil, err
	}
	return &slotReader{ReadCloser: r, slotSource: s}, nil
}

type slotReader struct {
	io.ReadCloser
	slotSource
	closed bool
}

func (r *slotReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.read.Add(int64(n))
	r.total.Add(float64(n))
	return n, err
}

func (r *slotReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	<-r.slots
	return r.ReadCloser.Close()
}
