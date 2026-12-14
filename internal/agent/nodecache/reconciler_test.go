package nodecache

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3/s3test"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

const node = "gpu-node-1"

type env struct {
	t    *testing.T
	c    client.Client
	srv  *s3test.Server
	root string
	r    *Reconciler
	now  time.Time
	// inUse answers the reconciler's mount counts; nil means nothing is mounted.
	inUse func() map[manifest.RevisionName]int32
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, srv: s3test.NewServer(t, "mirror"), root: t.TempDir(), now: t0}
	objs = append(objs, &v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: node}})
	e.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&v1alpha1.NodeCache{}).Build()
	st, err := store.Open(e.root)
	if err != nil {
		t.Fatal(err)
	}
	mirror := func(loc s3.Location) source.Source { return s3.New(e.srv.Client(), loc, s3.Options{}) }
	inUse := func() (map[manifest.RevisionName]int32, error) {
		if e.inUse == nil {
			return nil, nil
		}
		return e.inUse(), nil
	}
	e.r = New(t.Context(), e.c, st, mirror, Config{NodeName: node, Workers: 2, DiskReadBps: 345e6, InUse: inUse}, func() time.Time { return e.now })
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

func (e *env) nodeCache() *v1alpha1.NodeCache {
	e.t.Helper()
	var nc v1alpha1.NodeCache
	if err := e.c.Get(e.t.Context(), types.NamespacedName{Name: node}, &nc); err != nil {
		e.t.Fatal(err)
	}
	return &nc
}

func (e *env) setSpec(revs ...string) {
	e.t.Helper()
	nc := e.nodeCache()
	nc.Spec.Revisions = nil
	for _, r := range revs {
		nc.Spec.Revisions = append(nc.Spec.Revisions, v1alpha1.NodeRevision{Name: r})
	}
	if err := e.c.Update(e.t.Context(), nc); err != nil {
		e.t.Fatal(err)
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
		t.Errorf("io %+v, want the startup disk number and a measured mirror number", st.IO)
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
