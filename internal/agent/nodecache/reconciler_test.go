package nodecache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/compile"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3/s3test"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

const (
	node    = "gpu-node-1"
	agentNS = "modelwarm-system"
)

// hub serves file reads of acme/model the way Hugging Face does, ranges included.
type hub struct {
	*httptest.Server
	files map[string][]byte

	mu sync.Mutex
	// token, when set, is the bearer token reads need, as for a gated repo.
	token string
	// limited is how many reads still get a 429 asking to retry after 30 s.
	limited int
	auth    []string
}

func newHub(t *testing.T) *hub {
	h := &hub{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /acme/model/resolve/{commit}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.auth = append(h.auth, r.Header.Get("Authorization"))
		token, limited := h.token, h.limited > 0
		if limited {
			h.limited--
		}
		h.mu.Unlock()
		b, ok := h.files[r.PathValue("path")]
		switch {
		case token != "" && r.Header.Get("Authorization") != "Bearer "+token:
			w.Header().Set("X-Error-Code", "GatedRepo")
			http.Error(w, "Access to model acme/model is restricted.", http.StatusUnauthorized)
		case limited:
			w.Header().Set("Retry-After", "30")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case !ok:
			http.Error(w, "Entry not found", http.StatusNotFound)
		default:
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
		}
	})
	h.Server = httptest.NewServer(mux)
	t.Cleanup(h.Close)
	return h
}

func (h *hub) reads() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.auth)
}

type env struct {
	t    *testing.T
	c    client.Client
	srv  *s3test.Server
	hub  *hub
	root string
	r    *Reconciler
	now  time.Time
	// inUse answers the reconciler's mount counts; nil means nothing is mounted.
	inUse func() map[manifest.RevisionName]int32
	// gpu answers the reconciler's GPU reads; nil means the node has no NVIDIA driver.
	gpu func() (*v1alpha1.NodeGPU, error)
	// revisionReads are the reconciler's reads of ModelRevisions: "get <name>", or "list".
	revisionReads []string
	trees         *compile.Store
	// capture answers the reconciler's capture requests; nil fails them.
	capture func(v1alpha1.NodeCapture, compilekey.NodeClass) v1alpha1.NodeCaptureStatus
	// space is the store's filesystem, with the agent's default floor.
	space *space
	// pulls are the node's pull readers, as the agent's cache shows them.
	pulls *fakePulls
	rec   *events.FakeRecorder
	// failStatus makes every status write fail.
	failStatus bool
	// stale, when set, is the NodeCache every read by the agent gets, as from a cache that has not seen the last write.
	stale *v1alpha1.NodeCache
}

// space is a filesystem's size and free space as a test sets them. The store's own writes do not change them.
type space struct {
	mu             sync.Mutex
	capacity, free int64
}

func (s *space) statfs() (int64, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacity, s.free, nil
}

func (s *space) setFree(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.free = n
}

func (s *space) floor() int64 { return s.capacity * store.DefaultFloorPercent / 100 }

// disk is the store disk as the agent finds it at startup.
type disk struct {
	// io is the NodeCache's status.io.
	io *v1alpha1.NodeIO
	// probed says the store's filesystem was measured before.
	probed bool
	probe  func() (int64, error)
}

// newEnv starts on a disk measured before at 345 MB/s, which must not be measured again.
func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	at := metav1.NewTime(t0.Add(-time.Hour))
	return newEnvOn(t, disk{io: &v1alpha1.NodeIO{DiskReadBps: 345e6, MeasuredAt: &at}, probed: true, probe: func() (int64, error) {
		t.Error("measured a disk whose number the status has")
		return 0, errors.New("unexpected probe")
	}}, objs...)
}

func newEnvOn(t *testing.T, d disk, objs ...client.Object) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, srv: s3test.NewServer(t, "mirror"), hub: newHub(t), root: t.TempDir(), now: t0, space: &space{capacity: 1 << 40, free: 1 << 39},
		pulls: &fakePulls{}, rec: events.NewFakeRecorder(16)}
	objs = append(objs, &v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: node, UID: "uid-nodecache"}, Status: v1alpha1.NodeCacheStatus{IO: d.io}})
	e.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&v1alpha1.NodeCache{}).Build()
	st, err := store.OpenWith(e.root, store.Options{FloorPercent: store.DefaultFloorPercent, Statfs: e.space.statfs})
	if err != nil {
		t.Fatal(err)
	}
	mirror := func(loc s3.Location) (source.Source, error) { return s3.New(e.srv.Client(), loc, s3.Options{}), nil }
	inUse := func() (map[manifest.RevisionName]int32, error) {
		if e.inUse == nil {
			return nil, nil
		}
		return e.inUse(), nil
	}
	api := interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.ModelRevision); ok {
				e.revisionReads = append(e.revisionReads, "get "+key.Name)
			}
			if nc, ok := obj.(*v1alpha1.NodeCache); ok && e.stale != nil {
				e.stale.DeepCopyInto(nc)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*v1alpha1.ModelRevisionList); ok {
				e.revisionReads = append(e.revisionReads, "list")
			}
			return c.List(ctx, list, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if e.failStatus {
				return errors.New("status write refused")
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
	gpu := func() (*v1alpha1.NodeGPU, error) {
		if e.gpu == nil {
			return nil, nil
		}
		return e.gpu()
	}
	if e.trees, err = compile.Open(e.root); err != nil {
		t.Fatal(err)
	}
	capture := func(c v1alpha1.NodeCapture, n compilekey.NodeClass) v1alpha1.NodeCaptureStatus {
		if e.capture == nil {
			return v1alpha1.NodeCaptureStatus{PodUID: c.PodUID, Phase: v1alpha1.CaptureFailed, Message: "no capture in this test"}
		}
		return e.capture(c, n)
	}
	e.r = New(t.Context(), api, api, st, mirror, Config{NodeName: node, Workers: 2, ProbeDisk: d.probe, DiskProbed: d.probed,
		InUse: inUse, Namespace: agentNS, HF: hf.Client{BaseURL: e.hub.URL}, GPU: gpu, Trees: e.trees, Capture: capture,
		Pulls: e.pulls, PullDeadline: 15 * time.Minute, Events: e.rec},
		func() time.Time { return e.now })
	t.Cleanup(func() {
		e.r.fetcher.wait()
		st.Close()
	})
	return e
}

// upload puts a revision's blobs in the fake mirror.
func (e *env) upload(m manifest.Manifest, contents map[string][]byte) {
	loc, _ := s3.ParseURI(testMirror)
	for _, f := range m.Files() {
		e.srv.PutObject(loc.Key(f.Digest), contents[f.Path])
	}
}

// reconcile runs one pass, lets the fetches it started finish, and moves the clock past the status rate limit.
func (e *env) reconcile() {
	e.t.Helper()
	if _, err := e.r.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}}); err != nil {
		e.t.Fatal(err)
	}
	e.r.fetcher.wait()
	e.now = e.now.Add(progressInterval)
}

// pass runs one reconcile without waiting for the fetches it starts.
func (e *env) pass() {
	e.t.Helper()
	if _, err := e.r.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}}); err != nil {
		e.t.Fatal(err)
	}
}

// holdReads makes every read of a fetch wait until release is called, and sends each read's context on the returned
// channel, so a test can see whether the fetch was cancelled.
func (e *env) holdReads() (reads <-chan context.Context, release func()) {
	opened := make(chan context.Context, 64)
	gate := make(chan struct{})
	open := e.r.fetcher.open
	e.r.fetcher.open = func(ctx context.Context, j job) (source.Source, error) {
		src, err := open(ctx, j)
		return heldSource{src: src, gate: gate, opened: opened}, err
	}
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	e.t.Cleanup(release)
	return opened, release
}

type heldSource struct {
	src    source.Source
	gate   chan struct{}
	opened chan context.Context
}

func (h heldSource) Open(ctx context.Context, f manifest.File, off, n int64) (io.ReadCloser, error) {
	select {
	case h.opened <- ctx:
	default:
	}
	select {
	case <-h.gate:
		return h.src.Open(ctx, f, off, n)
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (e *env) nodeCache() *v1alpha1.NodeCache {
	e.t.Helper()
	var nc v1alpha1.NodeCache
	if err := e.c.Get(e.t.Context(), types.NamespacedName{Name: node}, &nc); err != nil {
		e.t.Fatal(err)
	}
	return &nc
}

// setSpec places revisions on the node for the mirror.
func (e *env) setSpec(revs ...string) {
	e.t.Helper()
	var entries []v1alpha1.NodeRevision
	for _, r := range revs {
		entries = append(entries, v1alpha1.NodeRevision{Name: r, Source: v1alpha1.SourceMirror})
	}
	e.setEntries(entries...)
}

func (e *env) setEntries(entries ...v1alpha1.NodeRevision) {
	e.t.Helper()
	nc := e.nodeCache()
	nc.Spec.Revisions = entries
	if err := e.c.Update(e.t.Context(), nc); err != nil {
		e.t.Fatal(err)
	}
}

// countMirrorReads counts the requests the fake mirror gets from now on.
func (e *env) countMirrorReads() func() int {
	var mu sync.Mutex
	n := 0
	e.srv.Fail(func(*http.Request) (int, string) {
		mu.Lock()
		defer mu.Unlock()
		n++
		return 0, ""
	})
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

func (e *env) status(rev string) v1alpha1.NodeRevisionStatus {
	e.t.Helper()
	for _, s := range e.nodeCache().Status.Revisions {
		if s.Name == rev {
			return s
		}
	}
	e.t.Fatalf("no status for %s in %+v", rev, e.nodeCache().Status)
	return v1alpha1.NodeRevisionStatus{}
}

func (e *env) tmpEntries() []string {
	e.t.Helper()
	entries, err := os.ReadDir(filepath.Join(e.root, "tmp"))
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, d := range entries {
		out = append(out, d.Name())
	}
	return out
}

var weights = map[string][]byte{
	"config.json":       []byte(`{"architectures":["Qwen2ForCausalLM"]}`),
	"model.safetensors": bytes.Repeat([]byte("weights!"), 40000),
	"tokenizer.json":    bytes.Repeat([]byte("tok"), 5000),
}

func TestSpecMakesFilesAppearAndRemovalDeletesThem(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	e := newEnv(t, rev)
	e.upload(m, weights)
	e.setSpec("hf-qwen")

	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseFetching {
		t.Fatalf("after the first pass: %+v, want Fetching", got)
	}
	e.reconcile()
	got := e.status("hf-qwen")
	if got.Phase != v1alpha1.PhaseReady || got.Bytes != m.Size() || got.VerifiedAt == nil {
		t.Fatalf("after the fetch: %+v, want Ready with %d bytes and verifiedAt", got, m.Size())
	}
	for p, want := range weights {
		b, err := os.ReadFile(filepath.Join(e.root, "revisions", "hf-qwen", p))
		if err != nil || !bytes.Equal(b, want) {
			t.Errorf("%s on disk differs from the mirror (err %v)", p, err)
		}
	}
	st := e.nodeCache().Status
	if st.CapacityBytes <= 0 || st.FreeBytes <= 0 {
		t.Errorf("capacity %d, free %d; want both set", st.CapacityBytes, st.FreeBytes)
	}
	if st.IO == nil || st.IO.DiskReadBps != 345e6 || st.IO.MirrorReadBps <= 0 || st.IO.MeasuredAt == nil {
		t.Errorf("io %+v, want the disk number from before and a measured mirror number", st.IO)
	}

	e.setSpec()
	e.reconcile()
	if _, err := os.Stat(filepath.Join(e.root, "revisions", "hf-qwen")); !os.IsNotExist(err) {
		t.Errorf("revision dir after removal from spec: err = %v, want not exist", err)
	}
	if n := len(e.nodeCache().Status.Revisions); n != 0 {
		t.Errorf("status lists %d revisions, want 0", n)
	}
}

// A restart on a disk measured before keeps its number without reading the disk for seconds again.
func TestDiskMeasuredBeforeIsNotMeasuredAgain(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	if io := e.nodeCache().Status.IO; io == nil || io.DiskReadBps != 345e6 {
		t.Errorf("io %+v, want the disk number from before", io)
	}
}

// waitDiskProbe waits for the background disk probe to end, which wakes the reconciler.
func (e *env) waitDiskProbe() {
	e.t.Helper()
	select {
	case <-e.r.events:
	case <-time.After(10 * time.Second):
		e.t.Fatal("the disk probe did not end")
	}
}

// The probe reads the disk for seconds. It runs after startup, and fetches wait for it, so it measures an idle disk.
func TestDiskIsMeasuredInTheBackgroundBeforeAnyFetch(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	gate := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	e := newEnvOn(t, disk{probe: func() (int64, error) {
		<-gate
		return 5e8, nil
	}}, rev)
	e.upload(m, weights)
	e.setSpec("hf-qwen")

	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhasePending || got.Message != msgDiskProbe {
		t.Fatalf("while the disk is measured: %+v, want Pending %q", got, msgDiskProbe)
	}
	if _, err := os.Stat(filepath.Join(e.root, "revisions", "hf-qwen")); !os.IsNotExist(err) {
		t.Errorf("revision dir while the disk is measured: err = %v, want not exist", err)
	}
	close(gate)
	e.waitDiskProbe()
	e.reconcile()
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
		t.Fatalf("after the probe: %+v, want Ready", got)
	}
	if io := e.nodeCache().Status.IO; io == nil || io.DiskReadBps != 5e8 || io.MeasuredAt == nil {
		t.Errorf("io %+v, want the measured disk number", io)
	}
}

// A store on another device than the one measured, such as a replaced instance-store disk, is measured again.
func TestDiskOnAnotherDeviceIsMeasuredAgain(t *testing.T) {
	at := metav1.NewTime(t0.Add(-time.Hour))
	e := newEnvOn(t, disk{io: &v1alpha1.NodeIO{DiskReadBps: 345e6, MeasuredAt: &at}, probed: false,
		probe: func() (int64, error) { return 5e8, nil }})
	e.reconcile()
	e.waitDiskProbe()
	e.reconcile()
	if io := e.nodeCache().Status.IO; io == nil || io.DiskReadBps != 5e8 {
		t.Errorf("io %+v, want the new disk's number", io)
	}
}

// A store on another device than the one measured, whose probe fails, has no disk number. With no mirror number
// either, status.io is absent.
func TestFailedProbeOnAnotherDeviceLeavesNoIO(t *testing.T) {
	at := metav1.NewTime(t0.Add(-time.Hour))
	e := newEnvOn(t, disk{io: &v1alpha1.NodeIO{DiskReadBps: 345e6, MeasuredAt: &at}, probed: false,
		probe: func() (int64, error) { return 0, errors.New("no O_DIRECT") }})
	e.reconcile()
	e.waitDiskProbe()
	e.reconcile()
	if io := e.nodeCache().Status.IO; io != nil {
		t.Errorf("io %+v, want none", io)
	}
}

// In direct mode nothing reads the mirror, so status.io has no mirrorReadBps.
func TestUnmeasuredMirrorIsAbsentFromStatus(t *testing.T) {
	e := newEnv(t)
	e.reconcile()
	b, err := json.Marshal(e.nodeCache().Status.IO)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"diskReadBps"`)) || bytes.Contains(b, []byte(`"mirrorReadBps"`)) {
		t.Errorf("status.io %s, want diskReadBps and no mirrorReadBps", b)
	}
}

func TestMountedRevisionIsKeptUntilTheLastPodUnmounts(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	e := newEnv(t, rev)
	e.upload(m, weights)
	e.setSpec("hf-qwen")
	e.reconcile()
	e.reconcile()
	name, _ := manifest.ParseRevisionName("hf-qwen")
	dir := filepath.Join(e.root, "revisions", "hf-qwen")
	mounted := map[manifest.RevisionName]int32{name: 2}

	e.inUse = func() map[manifest.RevisionName]int32 { return mounted }
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady || got.InUse != 2 {
		t.Fatalf("mounted by two pods: %+v, want Ready with inUse 2", got)
	}

	e.setSpec()
	e.reconcile()
	got := e.status("hf-qwen")
	if got.Phase != v1alpha1.PhaseReady || got.InUse != 2 || got.Message != msgKept || got.VerifiedAt == nil {
		t.Fatalf("left the spec while mounted: %+v, want Ready, inUse 2, %q", got, msgKept)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("revision dir while mounted: %v", err)
	}

	e.inUse = nil
	e.reconcile()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("revision dir after the last unmount: err = %v, want not exist", err)
	}
	if n := len(e.nodeCache().Status.Revisions); n != 0 {
		t.Errorf("status lists %d revisions after removal, want 0", n)
	}
}

// A publish can land after the reconcile read the mounts and before it removes the revision. The removal checks again
// under the revision's lock and keeps it.
func TestPublishBetweenDecideAndRemoveKeepsTheRevision(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	e := newEnv(t, rev)
	e.upload(m, weights)
	e.setSpec("hf-qwen")
	e.reconcile()
	e.reconcile()
	name, _ := manifest.ParseRevisionName("hf-qwen")
	e.setSpec()
	calls := 0
	e.inUse = func() map[manifest.RevisionName]int32 {
		calls++
		if calls == 1 {
			return nil
		}
		return map[manifest.RevisionName]int32{name: 1}
	}
	e.reconcile()
	if calls != 2 {
		t.Fatalf("mounts read %d times, want twice: once to decide, once under the lock", calls)
	}
	if _, err := os.Stat(filepath.Join(e.root, "revisions", "hf-qwen")); err != nil {
		t.Fatalf("revision removed under a pod that mounted it: %v", err)
	}
	e.reconcile()
	if got := e.status("hf-qwen"); got.InUse != 1 || got.Message != msgKept {
		t.Errorf("next pass: %+v, want kept with inUse 1", got)
	}
}

func TestFailedFetchRetriesAndPartialIsDroppedWithItsRevision(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	e := newEnv(t, rev)
	e.upload(m, weights)
	e.setSpec("hf-qwen")
	var big manifest.File
	for _, f := range m.Files() {
		if f.Path == "model.safetensors" {
			big = f
		}
	}
	e.srv.Fail(func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, big.Digest.Hex()) {
			return http.StatusServiceUnavailable, "SlowDown"
		}
		return 0, ""
	})

	e.reconcile()
	e.reconcile()
	got := e.status("hf-qwen")
	if got.Phase != v1alpha1.PhaseFailed || !strings.Contains(got.Message, "model.safetensors") {
		t.Fatalf("after a failing fetch: %+v, want Failed naming the file", got)
	}
	partial := big.Digest.Alg().String() + "-" + big.Digest.Hex()
	if tmp := e.tmpEntries(); !slices.Contains(tmp, partial) {
		t.Fatalf("tmp holds %v, want the partial download %s among them", tmp, partial)
	}

	e.srv.Fail(nil)
	e.now = e.now.Add(retryBase)
	e.reconcile()
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
		t.Fatalf("after the retry: %+v, want Ready", got)
	}

	// A second revision fails the same way, then leaves the spec: its partial download goes with it.
	other := map[string][]byte{"model.safetensors": bytes.Repeat([]byte("other!"), 30000)}
	rev2, m2 := revisionOf(t, "hf-other", true, other)
	if err := e.c.Create(t.Context(), rev2); err != nil {
		t.Fatal(err)
	}
	e.upload(m2, other)
	e.srv.Fail(func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, m2.Files()[0].Digest.Hex()) {
			return http.StatusServiceUnavailable, "SlowDown"
		}
		return 0, ""
	})
	e.setSpec("hf-qwen", "hf-other")
	e.reconcile()
	e.reconcile()
	if got := e.status("hf-other"); got.Phase != v1alpha1.PhaseFailed || len(e.tmpEntries()) != 1 {
		t.Fatalf("hf-other %+v, tmp %v; want Failed with one partial download", got, e.tmpEntries())
	}
	e.setSpec("hf-qwen")
	e.reconcile()
	if tmp := e.tmpEntries(); len(tmp) != 0 {
		t.Errorf("tmp holds %v after hf-other left the spec, want nothing", tmp)
	}
	if _, err := os.Stat(filepath.Join(e.root, "revisions", "hf-other")); !os.IsNotExist(err) {
		t.Errorf("hf-other dir: err = %v, want not exist", err)
	}
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
		t.Errorf("hf-qwen %+v, want still Ready", got)
	}
}

// A revision that would take the disk below the floor is not started, and its status says why. It starts on its own
// once the space is back.
func TestFetchWaitsForRoomAboveTheFloor(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	e := newEnv(t, rev)
	e.upload(m, weights)
	e.space.setFree(e.space.floor() + m.Size() - 1)
	e.setSpec("hf-qwen")

	e.reconcile()
	want := fmt.Sprintf(msgNoRoom, m.Size(), m.Size()-1, e.space.floor())
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseFailed || got.Message != want {
		t.Fatalf("with one byte too few: %+v, want Failed with %q", got, want)
	}
	if tmp := e.tmpEntries(); len(tmp) != 0 {
		t.Fatalf("tmp holds %v, want nothing: the fetch must not start", tmp)
	}

	e.space.setFree(e.space.floor() + m.Size())
	e.reconcile()
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
		t.Fatalf("once the space is back: %+v, want Ready", got)
	}
}

// Something else that fills the disk mid-fetch stops the fetch at its next file. The agent waits for space, and then
// resumes the fetch on its own.
func TestFetchStopsAtTheFloorAndResumes(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	e := newEnv(t, rev)
	e.upload(m, weights)
	e.setSpec("hf-qwen")
	reads, release := e.holdReads()
	e.pass()
	// Both workers have started a file, config.json and model.safetensors, and wait to read it.
	<-reads
	<-reads
	e.space.setFree(e.space.floor())
	release()
	e.r.fetcher.wait()
	e.now = e.now.Add(progressInterval)

	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseFailed || !strings.Contains(got.Message, store.ErrBelowFloor.Error()) ||
		!strings.Contains(got.Message, "tokenizer.json") {
		t.Fatalf("after the disk filled: %+v, want Failed at the floor, naming tokenizer.json", got)
	}
	e.now = e.now.Add(retryBase)
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseFailed || !strings.HasPrefix(got.Message, "waiting for disk space") {
		t.Fatalf("after the backoff with the disk still full: %+v, want Failed, waiting for disk space", got)
	}
	if e.r.fetcher.snapshot()[revName(t, "hf-qwen")].running {
		t.Fatal("a fetch runs with no room for it")
	}

	e.space.setFree(e.space.floor() + m.Size())
	e.reconcile()
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
		t.Fatalf("once the space is back: %+v, want Ready", got)
	}
}

// Every agent watching every ModelRevision would cost each node a copy of all of them, and the API server a watch per
// node. A spec never changes and a mirror once set stays, so the agent reads by name only the revisions its NodeCache
// names, and each only until it has what its entry needs.
func TestReadsOnlyTheRevisionsItsNodeCacheNames(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", true, weights)
	other, _ := revisionOf(t, "hf-other", true, weights)
	e := newEnv(t, rev, other)
	e.upload(m, weights)
	e.setSpec("hf-qwen")
	e.reconcile()
	e.reconcile()
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
		t.Fatalf("%+v, want Ready", got)
	}
	if want := []string{"get hf-qwen"}; !slices.Equal(e.revisionReads, want) {
		t.Errorf("ModelRevision reads = %q, want %q", e.revisionReads, want)
	}
}

func TestPendingUntilMirrored(t *testing.T) {
	rev, m := revisionOf(t, "hf-qwen", false, weights)
	e := newEnv(t, rev)
	e.upload(m, weights)
	e.setSpec("hf-qwen")
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhasePending || got.Message != msgNoMirror {
		t.Fatalf("%+v, want Pending %q", got, msgNoMirror)
	}
	rev.Status.Mirror = &v1alpha1.Mirror{URI: testMirror}
	if err := e.c.Update(t.Context(), rev); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
		t.Fatalf("%+v, want Ready once mirrored", got)
	}
}

// Without the mirror, a gated revision comes straight from the origin with the token from the Secret its entry names,
// and the mirror is never read.
func TestOriginFetchSendsTheTokenFromItsSecret(t *testing.T) {
	rev, m := revisionOf(t, "hf-gated", false, weights)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: agentNS, Name: "mw-cred-hf-gated"}, Data: map[string][]byte{"token": []byte("hf_good\n")}}
	e := newEnv(t, rev, secret)
	e.hub.files, e.hub.token = weights, "hf_good"
	mirrorReads := e.countMirrorReads()
	e.setEntries(v1alpha1.NodeRevision{Name: "hf-gated", Source: v1alpha1.SourceOrigin, CredentialsSecret: "mw-cred-hf-gated"})

	e.reconcile()
	e.reconcile()
	if got := e.status("hf-gated"); got.Phase != v1alpha1.PhaseReady || got.Bytes != m.Size() {
		t.Fatalf("%+v, want Ready with %d bytes", got, m.Size())
	}
	for p, want := range weights {
		if b, err := os.ReadFile(filepath.Join(e.root, "revisions", "hf-gated", p)); err != nil || !bytes.Equal(b, want) {
			t.Errorf("%s on disk differs from the origin (err %v)", p, err)
		}
	}
	reads := e.hub.reads()
	if len(reads) == 0 || slices.ContainsFunc(reads, func(a string) bool { return a != "Bearer hf_good" }) {
		t.Errorf("origin reads sent %q, want every one with the token", reads)
	}
	if n := mirrorReads(); n != 0 {
		t.Errorf("%d mirror requests for an origin fetch", n)
	}
	if io := e.nodeCache().Status.IO; io == nil || io.MirrorReadBps != 0 {
		t.Errorf("io %+v, want the disk number and no mirror probe", io)
	}
}

func TestOriginFetchFailsWithoutItsToken(t *testing.T) {
	rev, _ := revisionOf(t, "hf-gated", false, weights)
	e := newEnv(t, rev)
	e.hub.files, e.hub.token = weights, "hf_good"
	for _, tc := range []struct {
		entry v1alpha1.NodeRevision
		want  string
	}{
		{v1alpha1.NodeRevision{Name: "hf-gated", Source: v1alpha1.SourceOrigin}, "unauthorized"},
		{v1alpha1.NodeRevision{Name: "hf-gated", Source: v1alpha1.SourceOrigin, CredentialsSecret: "mw-cred-missing"}, "read credentials"},
	} {
		e.setEntries(tc.entry)
		e.now = e.now.Add(retryMax)
		e.reconcile()
		e.reconcile()
		if got := e.status("hf-gated"); got.Phase != v1alpha1.PhaseFailed || !strings.Contains(got.Message, tc.want) {
			t.Errorf("credentials %q: %+v, want Failed saying %q", tc.entry.CredentialsSecret, got, tc.want)
		}
	}
}

// A fetch runs on while its entry keeps its source. When the entry moves to the other source, as when the mirror is
// turned on or off, the fetch stops and the revision is read from the new source. Once the mirror is on, the origin is
// not read again, even before the revision is mirrored.
func TestFetchFollowsItsEntrysSource(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to v1alpha1.FetchSource
	}{
		{"mirror turned on", v1alpha1.SourceOrigin, v1alpha1.SourceMirror},
		{"mirror turned off", v1alpha1.SourceMirror, v1alpha1.SourceOrigin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rev, m := revisionOf(t, "hf-qwen", tc.from == v1alpha1.SourceMirror, weights)
			e := newEnv(t, rev)
			e.hub.files = weights
			e.upload(m, weights)
			reads, release := e.holdReads()

			e.setEntries(v1alpha1.NodeRevision{Name: "hf-qwen", Source: tc.from})
			e.pass()
			ctx := <-reads
			e.pass()
			if ctx.Err() != nil {
				t.Fatal("the fetch was cancelled though its entry kept its source")
			}
			e.setEntries(v1alpha1.NodeRevision{Name: "hf-qwen", Source: tc.to})
			e.pass()
			if ctx.Err() == nil {
				t.Fatalf("the fetch from %s runs on after its entry moved to %s", tc.from, tc.to)
			}
			release()
			e.r.fetcher.wait()
			originReads := len(e.hub.reads())

			e.now = e.now.Add(progressInterval)
			e.reconcile()
			if tc.to == v1alpha1.SourceMirror {
				if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhasePending || got.Message != msgNoMirror {
					t.Fatalf("before the mirror is done: %+v, want Pending %q", got, msgNoMirror)
				}
				rev.Status.Mirror = &v1alpha1.Mirror{URI: testMirror}
				if err := e.c.Update(t.Context(), rev); err != nil {
					t.Fatal(err)
				}
				e.reconcile()
			}
			e.reconcile()
			if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
				t.Fatalf("%+v, want Ready from %s", got, tc.to)
			}
			if n := len(e.hub.reads()) - originReads; (tc.to == v1alpha1.SourceMirror) != (n == 0) {
				t.Errorf("%d origin reads after the entry moved to %s", n, tc.to)
			}
		})
	}
}

// A 429 from the origin fails the fetch, and the retry waits exactly as long as the origin asked.
func TestOrigin429IsRetriedAfterTheGivenDelay(t *testing.T) {
	rev, _ := revisionOf(t, "hf-qwen", false, weights)
	e := newEnv(t, rev)
	e.hub.files, e.hub.limited = weights, 1
	e.setEntries(v1alpha1.NodeRevision{Name: "hf-qwen", Source: v1alpha1.SourceOrigin})

	e.reconcile()
	e.reconcile()
	got := e.status("hf-qwen")
	if got.Phase != v1alpha1.PhaseFailed || !strings.Contains(got.Message, "429") || !strings.Contains(got.Message, "retry after 30s") {
		t.Fatalf("%+v, want Failed with the 429 and its delay", got)
	}
	before := len(e.hub.reads())
	e.now = t0.Add(29 * time.Second)
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseFailed || len(e.hub.reads()) != before {
		t.Fatalf("before the delay: %+v and %d new reads, want Failed with none", got, len(e.hub.reads())-before)
	}
	e.now = t0.Add(30 * time.Second)
	e.reconcile()
	e.reconcile()
	if got := e.status("hf-qwen"); got.Phase != v1alpha1.PhaseReady {
		t.Fatalf("after the delay: %+v, want Ready", got)
	}
}

// The node's GPUs go out in the one status patch, follow a driver reloaded under the agent, and a read that fails
// leaves only status.gpu out: the rest of the status is still written, and the pass does not fail.
func TestStatusReportsTheNodesGPUs(t *testing.T) {
	e := newEnv(t)
	a10g := &v1alpha1.NodeGPU{Models: []string{"NVIDIA A10G"}, DriverMajor: "620"}
	e.gpu = func() (*v1alpha1.NodeGPU, error) { return a10g, nil }
	e.reconcile()
	if got := e.nodeCache().Status.GPU; !reflect.DeepEqual(got, a10g) {
		t.Fatalf("status.gpu = %+v, want %+v", got, a10g)
	}

	reloaded := &v1alpha1.NodeGPU{Models: []string{"NVIDIA A10G"}, DriverMajor: "630"}
	e.gpu = func() (*v1alpha1.NodeGPU, error) { return reloaded, nil }
	e.reconcile()
	if got := e.nodeCache().Status.GPU; !reflect.DeepEqual(got, reloaded) {
		t.Fatalf("after a driver reload, status.gpu = %+v, want %+v", got, reloaded)
	}

	e.gpu = func() (*v1alpha1.NodeGPU, error) {
		return nil, errors.New("nvidia: a GPU's information has no Model line")
	}
	e.reconcile()
	if st := e.nodeCache().Status; st.GPU != nil || st.CapacityBytes <= 0 {
		t.Fatalf("after a failed read, status.gpu = %+v and capacity %d, want no gpu and the rest written", st.GPU, st.CapacityBytes)
	}

	e.gpu = nil
	e.reconcile()
	if got := e.nodeCache().Status.GPU; got != nil {
		t.Errorf("without a driver, status.gpu = %+v, want none", got)
	}
}
