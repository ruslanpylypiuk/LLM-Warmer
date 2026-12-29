package modelcache

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
)

const (
	gatedRepo = "meta-llama/Llama-3.1-8B"
	busyRepo  = "busy/repo"
	goodToken = "hf_good"
)

// hub is a Hugging Face endpoint shaped like the real one: the revision API answers for gated repos without a
// token, and only file reads check access.
type hub struct {
	*httptest.Server
	mu       sync.Mutex
	branches map[string]string // "repo@branch" -> commit
	// resolves counts the revision API's requests by repo.
	resolves map[string]int
}

func newHub(t *testing.T) *hub {
	h := &hub{resolves: map[string]int{}, branches: map[string]string{
		qwen + "@main":      qwenCommit,
		gatedRepo + "@main": "d04e592bb4f6aa9cfee91e2e20afa771667e1d4b",
	}}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.Close)
	return h
}

func (h *hub) move(repo, branch, commit string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.branches[repo+"@"+branch] = commit
}

func (h *hub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if rest, ok := strings.CutPrefix(r.URL.Path, "/api/models/"); ok {
		parts := strings.SplitN(rest, "/", 4) // owner, name, "revision", rev
		repo, rev := parts[0]+"/"+parts[1], parts[3]
		h.resolves[repo]++
		if repo == busyRepo {
			w.Header().Set("Retry-After", "7")
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		commit, ok := h.branches[repo+"@"+rev]
		if !ok && len(rev) == 40 {
			commit, ok = rev, true // any full commit id exists, including ones a branch has moved past
		}
		if !ok {
			w.Header().Set("X-Error-Code", "RevisionNotFound")
			http.Error(w, `{"error":"Invalid rev id"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(revisionJSON(commit, repo == gatedRepo))
		return
	}
	// /<owner>/<name>/resolve/<commit>/<path>
	if parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 4); parts[0]+"/"+parts[1] == gatedRepo &&
		r.Header.Get("Authorization") != "Bearer "+goodToken {
		w.Header().Set("X-Error-Code", "GatedRepo")
		w.Header().Set("X-Error-Message", "Access to model "+gatedRepo+" is restricted.")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// revisionJSON lists one LFS weight file, one small config file, and a README the include filter drops. Their
// digests derive from the commit, so a moved branch yields a different manifest.
func revisionJSON(commit string, gated bool) map[string]any {
	weights := sha256.Sum256([]byte(commit + "/model.safetensors"))
	config := sha1.Sum([]byte(commit + "/config.json"))
	readme := sha1.Sum([]byte(commit + "/README.md"))
	g := any(false)
	if gated {
		g = "manual"
	}
	return map[string]any{
		"sha":   commit,
		"gated": g,
		"siblings": []map[string]any{
			{"rfilename": "config.json", "blobId": hex.EncodeToString(config[:]), "size": 681},
			{"rfilename": "model.safetensors", "blobId": hex.EncodeToString(config[:]), "size": 988097824,
				"lfs": map[string]any{"sha256": hex.EncodeToString(weights[:]), "size": 988097824}},
			{"rfilename": "README.md", "blobId": hex.EncodeToString(readme[:]), "size": 3850},
		},
	}
}

type env struct {
	t      *testing.T
	ctx    context.Context
	c      client.Client
	hub    *hub
	r      *Reconciler
	gc     *GC
	now    time.Time
	mu     sync.Mutex
	writes []string
	// applied holds each server-side apply body, in order.
	applied [][]byte
	// afterWrite, when set, runs after each successful write.
	afterWrite func()
}

func (e *env) wrote(err error) error {
	if err == nil && e.afterWrite != nil {
		e.afterWrite()
	}
	return err
}

func newEnv(t *testing.T) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: context.Background(), hub: newHub(t), now: t0}
	record := func(verb string, obj client.Object) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.writes = append(e.writes, fmt.Sprintf("%s %T %s", verb, obj, client.ObjectKeyFromObject(obj)))
	}
	e.c = fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.ModelCache{}, &v1alpha1.ModelRevision{}).
		WithIndex(&v1alpha1.ModelCache{}, resolvedRevisionField, resolvedRevisionOf).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				record("create", obj)
				return e.wrote(c.Create(ctx, obj, opts...))
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				record("update", obj)
				return e.wrote(c.Update(ctx, obj, opts...))
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				record("patch", obj)
				return e.wrote(c.Patch(ctx, obj, p, opts...))
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				record("delete", obj)
				return e.wrote(c.Delete(ctx, obj, opts...))
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				record("update/"+sub, obj)
				return e.wrote(c.SubResource(sub).Update(ctx, obj, opts...))
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				record("patch/"+sub, obj)
				return e.wrote(c.SubResource(sub).Patch(ctx, obj, p, opts...))
			},
			SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				b, err := json.Marshal(obj)
				if err != nil {
					return err
				}
				e.mu.Lock()
				e.writes = append(e.writes, "apply/"+sub+" "+string(b))
				e.applied = append(e.applied, b)
				e.mu.Unlock()
				return e.wrote(c.SubResource(sub).Apply(ctx, obj, opts...))
			},
		}).
		Build()
	clock := func() time.Time { return e.now }
	e.r = &Reconciler{Client: e.c, APIReader: e.c, HF: hf.Client{HTTP: e.hub.Client(), BaseURL: e.hub.URL}, Now: clock}
	e.gc = &GC{Client: e.c, APIReader: e.c, TTL: time.Hour, Now: clock}
	return e
}

func (e *env) apply(objs ...client.Object) {
	e.t.Helper()
	for _, o := range objs {
		if err := e.c.Create(e.ctx, o); err != nil {
			e.t.Fatal(err)
		}
	}
	e.writes = nil
}

func (e *env) reconcile(ns, name string) (ctrl.Result, error) {
	e.t.Helper()
	return e.r.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
}

func (e *env) mustReconcile(ns, name string) {
	e.t.Helper()
	if _, err := e.reconcile(ns, name); err != nil {
		e.t.Fatalf("reconcile %s/%s: %v", ns, name, err)
	}
}

func (e *env) sweep(name string) ctrl.Result {
	e.t.Helper()
	res, err := e.gc.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		e.t.Fatalf("GC %s: %v", name, err)
	}
	return res
}

func (e *env) cache(ns, name string) *v1alpha1.ModelCache {
	e.t.Helper()
	var c v1alpha1.ModelCache
	if err := e.c.Get(e.ctx, types.NamespacedName{Namespace: ns, Name: name}, &c); err != nil {
		e.t.Fatal(err)
	}
	return &c
}

func (e *env) revision(name string) *v1alpha1.ModelRevision {
	e.t.Helper()
	var rev v1alpha1.ModelRevision
	if err := e.c.Get(e.ctx, types.NamespacedName{Name: name}, &rev); err != nil {
		e.t.Fatal(err)
	}
	return &rev
}

func (e *env) revisions() []v1alpha1.ModelRevision {
	e.t.Helper()
	var l v1alpha1.ModelRevisionList
	if err := e.c.List(e.ctx, &l); err != nil {
		e.t.Fatal(err)
	}
	return l.Items
}

func resolved(t *testing.T, c *v1alpha1.ModelCache) *metav1.Condition {
	t.Helper()
	cond := meta.FindStatusCondition(c.Status.Conditions, ConditionResolved)
	if cond == nil {
		t.Fatalf("%s/%s has no Resolved condition", c.Namespace, c.Name)
	}
	return cond
}

func tokenSecret(ns, token string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hf-token"}, Data: map[string][]byte{"token": []byte(token + "\n")}}
}

func TestPublicRepoIsSharedAcrossNamespaces(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "qwen", qwen, ""), newCache("team-b", "qwen", qwen, ""))
	for _, ns := range []string{"team-a", "team-b"} {
		res, err := e.reconcile(ns, "qwen")
		if err != nil {
			t.Fatalf("reconcile %s: %v", ns, err)
		}
		if res.RequeueAfter != RecheckInterval {
			t.Errorf("%s requeues after %v, want %v", ns, res.RequeueAfter, RecheckInterval)
		}
	}
	revs := e.revisions()
	if len(revs) != 1 {
		t.Fatalf("%d revisions, want 1 shared", len(revs))
	}
	rev := revs[0]
	if want := []string{"team-a", "team-b"}; !slices.Equal(rev.Status.AuthorizedNamespaces, want) {
		t.Errorf("authorizedNamespaces = %v, want %v", rev.Status.AuthorizedNamespaces, want)
	}
	m, err := rev.Spec.Manifest()
	if err != nil {
		t.Fatalf("stored manifest: %v", err)
	}
	if m.Len() != 2 || rev.Spec.Source.HuggingFace.Commit != qwenCommit {
		t.Errorf("revision has %d files at %s, want 2 (README filtered out) at %s", m.Len(), rev.Spec.Source.HuggingFace.Commit, qwenCommit)
	}
	for _, ns := range []string{"team-a", "team-b"} {
		c := e.cache(ns, "qwen")
		if c.Status.ResolvedRevision != rev.Name || c.Status.Commit != qwenCommit || c.Status.TotalBytes != m.Size() {
			t.Errorf("%s status = %+v", ns, c.Status)
		}
		if cond := resolved(t, c); cond.Status != metav1.ConditionTrue {
			t.Errorf("%s Resolved = %s/%s: %s", ns, cond.Status, cond.Reason, cond.Message)
		}
	}
}

func TestGatedRepoAuthorizesOnlyNamespacesWithAccess(t *testing.T) {
	e := newEnv(t)
	e.apply(tokenSecret("team-a", goodToken), newCache("team-a", "llama", gatedRepo, "hf-token"), newCache("team-b", "llama", gatedRepo, ""))
	if _, err := e.reconcile("team-a", "llama"); err != nil {
		t.Fatalf("team-a: %v", err)
	}
	if res, err := e.reconcile("team-b", "llama"); err != nil || res.RequeueAfter != AccessRetryInterval {
		t.Fatalf("team-b without a token: result %+v, err %v; want a quiet requeue after %v", res, err, AccessRetryInterval)
	}

	a, b := e.cache("team-a", "llama"), e.cache("team-b", "llama")
	if cond := resolved(t, a); cond.Status != metav1.ConditionTrue {
		t.Fatalf("team-a Resolved = %s/%s: %s", cond.Status, cond.Reason, cond.Message)
	}
	if cond := resolved(t, b); cond.Status != metav1.ConditionFalse || cond.Reason != ReasonUnauthorized {
		t.Errorf("team-b Resolved = %s/%s, want False/Unauthorized", cond.Status, cond.Reason)
	}
	if b.Status.ResolvedRevision != "" {
		t.Errorf("team-b resolvedRevision = %q, want none", b.Status.ResolvedRevision)
	}
	revs := e.revisions()
	if len(revs) != 1 || revs[0].Name != a.Status.ResolvedRevision {
		t.Fatalf("revisions = %v, want only team-a's %s", revs, a.Status.ResolvedRevision)
	}
	if got := revs[0].Status.AuthorizedNamespaces; !slices.Equal(got, []string{"team-a"}) {
		t.Errorf("authorizedNamespaces = %v, want [team-a]", got)
	}
}

// A 401 or 404 takes the revision away from the namespace at once, so the webhook and the CSI driver refuse new
// mounts. It leaves the files on the nodes until access has been failing for a day, so one bad answer from the origin
// does not delete a model from every node.
func TestLaterUnauthorizedRevokesAtOnceAndUnbindsADayLater(t *testing.T) {
	e := newEnv(t)
	secret := tokenSecret("team-a", goodToken)
	e.apply(secret, newCache("team-a", "llama", gatedRepo, "hf-token"))
	if _, err := e.reconcile("team-a", "llama"); err != nil {
		t.Fatal(err)
	}
	before := e.cache("team-a", "llama").Status

	secret.Data["token"] = []byte("hf_revoked")
	if err := e.c.Update(e.ctx, secret); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(RecheckInterval)
	failedAt := e.now
	if res, err := e.reconcile("team-a", "llama"); err != nil || res.RequeueAfter != AccessRetryInterval {
		t.Fatalf("recheck with a revoked token: result %+v, err %v; want a quiet requeue after %v", res, err, AccessRetryInterval)
	}
	after := e.cache("team-a", "llama")
	if cond := resolved(t, after); cond.Reason != ReasonUnauthorized || !cond.LastTransitionTime.Time.Equal(failedAt) {
		t.Errorf("Resolved = %s/%s since %v, want False/Unauthorized since %v", cond.Status, cond.Reason, cond.LastTransitionTime, failedAt)
	}
	if got := e.revision(before.ResolvedRevision).Status.AuthorizedNamespaces; len(got) != 0 {
		t.Errorf("authorizedNamespaces = %v, want team-a removed at once", got)
	}
	if after.Status.ResolvedRevision != before.ResolvedRevision || after.Status.TotalBytes != before.TotalBytes {
		t.Errorf("status = %+v, want the binding kept, so placement keeps the files on the nodes", after.Status)
	}

	e.now = failedAt.Add(RecheckInterval - AccessRetryInterval)
	e.mustReconcile("team-a", "llama")
	if got := e.cache("team-a", "llama").Status; got.ResolvedRevision != before.ResolvedRevision {
		t.Errorf("binding dropped after %v of failures, want it kept for %v", e.now.Sub(failedAt), RecheckInterval)
	}

	e.now = failedAt.Add(RecheckInterval)
	e.mustReconcile("team-a", "llama")
	if got := e.cache("team-a", "llama").Status; got.ResolvedRevision != "" || got.TotalBytes != 0 || got.Commit != before.Commit {
		t.Errorf("status after %v of failures = %+v, want no revision and the pinned commit %s kept", RecheckInterval, got, before.Commit)
	}
}

func TestRateLimitRequeuesAfterRetryAfter(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "busy", busyRepo, ""))
	res, err := e.reconcile("team-a", "busy")
	if err != nil {
		t.Fatalf("a 429 with Retry-After should requeue, not back off: %v", err)
	}
	if res.RequeueAfter != 7*time.Second {
		t.Errorf("RequeueAfter = %v, want 7s from Retry-After", res.RequeueAfter)
	}
	if cond := resolved(t, e.cache("team-a", "busy")); cond.Status != metav1.ConditionFalse || cond.Reason != ReasonRateLimited {
		t.Errorf("Resolved = %s/%s, want False/RateLimited", cond.Status, cond.Reason)
	}
	if n := len(e.revisions()); n != 0 {
		t.Errorf("%d revisions, want none", n)
	}
}

// The delay a 429 asks for holds every resolve with the same token, here none, so caches that resolve at once send the
// origin nothing more until it ends. A cache with a token of its own does not wait.
func TestRateLimitHoldsItsToken(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "busy", busyRepo, ""), newCache("team-b", "qwen", qwen, ""),
		tokenSecret("team-c", goodToken), newCache("team-c", "llama", gatedRepo, "hf-token"))
	if res, err := e.reconcile("team-a", "busy"); err != nil || res.RequeueAfter != 7*time.Second {
		t.Fatalf("busy: %+v, %v; want a requeue after 7s", res, err)
	}
	e.now = e.now.Add(2 * time.Second)
	e.mustReconcile("team-c", "llama")
	if cond := resolved(t, e.cache("team-c", "llama")); cond.Status != metav1.ConditionTrue {
		t.Errorf("llama, with a token of its own, during the hold: Resolved %s/%s, want True", cond.Status, cond.Reason)
	}
	res, err := e.reconcile("team-b", "qwen")
	if err != nil || res.RequeueAfter != 5*time.Second {
		t.Errorf("qwen during the hold: %+v, %v; want a requeue after the 5s left", res, err)
	}
	if cond := resolved(t, e.cache("team-b", "qwen")); cond.Reason != ReasonRateLimited || e.hub.resolves[qwen] != 0 {
		t.Errorf("qwen during the hold: Resolved %s, %d requests to the origin; want RateLimited and none", cond.Reason, e.hub.resolves[qwen])
	}
	e.now = e.now.Add(5 * time.Second)
	e.mustReconcile("team-b", "qwen")
	if cond := resolved(t, e.cache("team-b", "qwen")); cond.Status != metav1.ConditionTrue {
		t.Errorf("qwen after the hold: Resolved %s/%s, want True", cond.Status, cond.Reason)
	}
}

// Caches in many namespaces that resolve to one revision at once create it once and authorize every namespace.
func TestCachesResolveAtOnce(t *testing.T) {
	e := newEnv(t)
	var namespaces []string
	for i := range 8 {
		ns := fmt.Sprintf("team-%d", i)
		namespaces = append(namespaces, ns)
		e.apply(newCache(ns, "qwen", qwen, ""))
	}
	// As the workqueue does, a cache whose pass failed runs again.
	pending := slices.Clone(namespaces)
	for round := 0; len(pending) > 0; round++ {
		if round == 3 {
			t.Fatalf("caches %v still fail after 3 rounds", pending)
		}
		errs := make([]error, len(pending))
		var wg sync.WaitGroup
		for i, ns := range pending {
			wg.Go(func() { _, errs[i] = e.reconcile(ns, "qwen") })
		}
		wg.Wait()
		var again []string
		for i, err := range errs {
			if err != nil {
				t.Logf("round %d, %s: %v", round, pending[i], err)
				again = append(again, pending[i])
			}
		}
		pending = again
	}
	revs := e.revisions()
	if len(revs) != 1 {
		t.Fatalf("%d revisions, want 1", len(revs))
	}
	if got := revs[0].Status.AuthorizedNamespaces; !slices.Equal(got, namespaces) {
		t.Errorf("authorizedNamespaces %v, want %v", got, namespaces)
	}
	for _, ns := range namespaces {
		if c := e.cache(ns, "qwen"); c.Status.ResolvedRevision != revs[0].Name || resolved(t, c).Status != metav1.ConditionTrue {
			t.Errorf("%s: resolved to %q, Resolved %s; want %s and True", ns, c.Status.ResolvedRevision, resolved(t, c).Status, revs[0].Name)
		}
	}
}

// The API server refuses a revision it cannot hold, such as one with more files than the CRD allows. The cache then
// says why in its status rather than only in the controller's log.
func TestRefusedRevisionShowsInTheCacheStatus(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "qwen", qwen, ""))
	refused := apierrors.NewInvalid(schema.GroupKind{Group: v1alpha1.GroupVersion.Group, Kind: "ModelRevision"}, "hf-qwen",
		field.ErrorList{field.TooMany(field.NewPath("spec", "files"), 401, 400)})
	e.r.Client = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1alpha1.ModelRevision); ok {
				return refused
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	if _, err := e.reconcile("team-a", "qwen"); err == nil {
		t.Error("reconcile succeeded, want the refusal back so the workqueue backs off")
	}
	c := e.cache("team-a", "qwen")
	if cond := resolved(t, c); cond.Status != metav1.ConditionFalse || cond.Reason != ReasonError || !strings.Contains(cond.Message, refused.Error()) {
		t.Errorf("Resolved = %s/%s: %q, want False/Error with %q", cond.Status, cond.Reason, cond.Message, refused.Error())
	}
	if c.Status.ResolvedRevision != "" {
		t.Errorf("resolvedRevision = %q, want none: the revision does not exist", c.Status.ResolvedRevision)
	}
}

func TestReconcileTwiceWritesNothingTheSecondTime(t *testing.T) {
	e := newEnv(t)
	e.apply(tokenSecret("team-a", goodToken), newCache("team-a", "llama", gatedRepo, "hf-token"), newCache("team-b", "llama", gatedRepo, ""))
	for range 2 {
		e.mustReconcile("team-a", "llama")
		e.mustReconcile("team-b", "llama")
	}
	e.writes = nil
	e.now = e.now.Add(time.Minute)
	e.mustReconcile("team-a", "llama")
	e.mustReconcile("team-b", "llama")
	if len(e.writes) != 0 {
		t.Errorf("a repeat reconcile wrote %v", e.writes)
	}
}

// Placement applies status.nodes and the Ready condition under its own field manager. The API server keeps them only
// if this reconciler's apply never names them, whatever status it read.
func TestStatusApplyNamesOnlyItsOwnFields(t *testing.T) {
	e := newEnv(t)
	c := newCache("team-a", "qwen", qwen, "")
	e.apply(c)
	c.Status.Nodes = v1alpha1.NodeCounts{Desired: 2, Ready: 1}
	c.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: "Warming", LastTransitionTime: metav1.NewTime(t0)}}
	if err := e.c.Status().Update(e.ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := e.reconcile("team-a", "qwen"); err != nil {
		t.Fatal(err)
	}
	if len(e.applied) != 1 {
		t.Fatalf("%d status applies, want 1", len(e.applied))
	}
	var body struct {
		Status map[string]json.RawMessage `json:"status"`
	}
	if err := json.Unmarshal(e.applied[0], &body); err != nil {
		t.Fatal(err)
	}
	if got, want := slices.Sorted(maps.Keys(body.Status)), []string{"commit", "conditions", "observedGeneration", "resolvedRevision", "totalBytes"}; !slices.Equal(got, want) {
		t.Errorf("status fields applied = %v, want %v", got, want)
	}
	var conds []metav1.Condition
	if err := json.Unmarshal(body.Status["conditions"], &conds); err != nil {
		t.Fatal(err)
	}
	if len(conds) != 1 || conds[0].Type != ConditionResolved || conds[0].Status != metav1.ConditionTrue {
		t.Errorf("conditions applied = %+v, want only Resolved=True", conds)
	}
}

func TestPinKeepsTheCommitWhenTheBranchMoves(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "qwen", qwen, ""))
	if _, err := e.reconcile("team-a", "qwen"); err != nil {
		t.Fatal(err)
	}
	pinned := e.cache("team-a", "qwen").Status

	moved := strings.Repeat("b", 40)
	e.hub.move(qwen, "main", moved)
	if _, err := e.reconcile("team-a", "qwen"); err != nil {
		t.Fatal(err)
	}
	if got := e.cache("team-a", "qwen").Status; got.Commit != qwenCommit || got.ResolvedRevision != pinned.ResolvedRevision {
		t.Errorf("after the branch moved: commit %s revision %s, want %s %s", got.Commit, got.ResolvedRevision, qwenCommit, pinned.ResolvedRevision)
	}

	// A new cache sees the moved branch, which proves the hub really moved.
	e.apply(newCache("team-b", "qwen", qwen, ""))
	if _, err := e.reconcile("team-b", "qwen"); err != nil {
		t.Fatal(err)
	}
	if got := e.cache("team-b", "qwen").Status.Commit; got != moved {
		t.Errorf("new cache resolved to %s, want the moved branch %s", got, moved)
	}
	if n := len(e.revisions()); n != 2 {
		t.Errorf("%d revisions, want 2", n)
	}
}

func TestGCDeletesUnreferencedRevisionsAfterTTL(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "qwen", qwen, ""))
	if _, err := e.reconcile("team-a", "qwen"); err != nil {
		t.Fatal(err)
	}
	name := e.cache("team-a", "qwen").Status.ResolvedRevision
	annotation := func() (string, bool) {
		var rev v1alpha1.ModelRevision
		if err := e.c.Get(e.ctx, types.NamespacedName{Name: name}, &rev); err != nil {
			t.Fatal(err)
		}
		v, ok := rev.Annotations[UnreferencedSince]
		return v, ok
	}

	if res := e.sweep(name); res.RequeueAfter != 0 {
		t.Errorf("referenced revision requeues after %v", res.RequeueAfter)
	}
	if _, ok := annotation(); ok {
		t.Fatal("referenced revision was marked")
	}

	if err := e.c.Delete(e.ctx, e.cache("team-a", "qwen")); err != nil {
		t.Fatal(err)
	}
	if res := e.sweep(name); res.RequeueAfter != time.Hour {
		t.Errorf("newly unreferenced revision requeues after %v, want the TTL", res.RequeueAfter)
	}
	if v, _ := annotation(); v != t0.Format(time.RFC3339) {
		t.Errorf("%s = %q, want %s", UnreferencedSince, v, t0.Format(time.RFC3339))
	}

	// Referenced again before the TTL: the mark goes away.
	e.now = t0.Add(30 * time.Minute)
	e.apply(newCache("team-b", "qwen", qwen, ""))
	if _, err := e.reconcile("team-b", "qwen"); err != nil {
		t.Fatal(err)
	}
	e.sweep(name)
	if _, ok := annotation(); ok {
		t.Fatal("re-referenced revision is still marked")
	}

	// Unreferenced again: a fresh mark, kept until the TTL runs out, then deleted.
	if err := e.c.Delete(e.ctx, e.cache("team-b", "qwen")); err != nil {
		t.Fatal(err)
	}
	e.sweep(name)
	e.now = e.now.Add(59 * time.Minute)
	if res := e.sweep(name); res.RequeueAfter != time.Minute {
		t.Errorf("1 minute before the TTL: requeue after %v, want 1m", res.RequeueAfter)
	}
	if n := len(e.revisions()); n != 1 {
		t.Fatalf("revision deleted before the TTL")
	}
	e.now = e.now.Add(time.Minute)
	e.sweep(name)
	if n := len(e.revisions()); n != 0 {
		t.Errorf("%d revisions after the TTL, want 0", n)
	}
}

// A namespace may use a revision only while one of its caches does. Here team-b keeps the shared gated revision, and
// team-a's cache goes, so a pod in team-a must not be able to mount it any more.
func TestRemovingACacheRevokesItsNamespace(t *testing.T) {
	for name, remove := range map[string]func(t *testing.T, e *env, c *v1alpha1.ModelCache){
		"deleted": func(t *testing.T, e *env, c *v1alpha1.ModelCache) {
			if err := e.c.Delete(e.ctx, c); err != nil {
				t.Fatal(err)
			}
		},
		"being deleted": func(t *testing.T, e *env, c *v1alpha1.ModelCache) {
			c.Finalizers = []string{"example.com/hold"}
			if err := e.c.Update(e.ctx, c); err != nil {
				t.Fatal(err)
			}
			if err := e.c.Delete(e.ctx, c); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.apply(tokenSecret("team-a", goodToken), tokenSecret("team-b", goodToken),
				newCache("team-a", "llama", gatedRepo, "hf-token"), newCache("team-b", "llama", gatedRepo, "hf-token"))
			e.mustReconcile("team-a", "llama")
			e.mustReconcile("team-b", "llama")
			rev := e.cache("team-a", "llama").Status.ResolvedRevision

			remove(t, e, e.cache("team-a", "llama"))
			e.sweep(rev)
			if got := e.revision(rev).Status.AuthorizedNamespaces; !slices.Equal(got, []string{"team-b"}) {
				t.Errorf("authorizedNamespaces = %v, want [team-b]", got)
			}
		})
	}
}

// A cache that moves to another revision leaves its namespace authorized only on the new one, unless another cache
// there still uses the old one.
func TestMovingToAnotherRevisionRevokesTheOldOne(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "qwen", qwen, ""), newCache("team-a", "qwen-copy", qwen, ""))
	e.mustReconcile("team-a", "qwen")
	e.mustReconcile("team-a", "qwen-copy")
	old := e.cache("team-a", "qwen").Status.ResolvedRevision

	move := func(name string) string {
		c := e.cache("team-a", name)
		c.Spec.Source.HuggingFace.Include = []string{"*.safetensors"}
		c.Generation++
		if err := e.c.Update(e.ctx, c); err != nil {
			t.Fatal(err)
		}
		e.mustReconcile("team-a", name)
		moved := e.cache("team-a", name).Status.ResolvedRevision
		if moved == old {
			t.Fatalf("%s still names %s after its include changed", name, old)
		}
		e.sweep(old)
		e.sweep(moved)
		return moved
	}

	moved := move("qwen")
	if got := e.revision(old).Status.AuthorizedNamespaces; !slices.Equal(got, []string{"team-a"}) {
		t.Errorf("old revision authorizedNamespaces = %v, want [team-a] while qwen-copy uses it", got)
	}
	move("qwen-copy")
	if got := e.revision(old).Status.AuthorizedNamespaces; len(got) != 0 {
		t.Errorf("old revision authorizedNamespaces = %v, want none once no cache uses it", got)
	}
	if got := e.revision(moved).Status.AuthorizedNamespaces; !slices.Equal(got, []string{"team-a"}) {
		t.Errorf("new revision authorizedNamespaces = %v, want [team-a]", got)
	}
}

// GC runs whenever a revision or a cache changes, so it can run between any two writes of a reconcile. A namespace
// whose cache is binding a revision must come out of it authorized.
func TestGCBetweenTheWritesOfABindKeepsTheNamespace(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "qwen", qwen, ""))
	sweeping := false
	e.afterWrite = func() {
		if sweeping {
			return
		}
		sweeping = true
		defer func() { sweeping = false }()
		for _, rev := range e.revisions() {
			e.sweep(rev.Name)
		}
	}
	e.mustReconcile("team-a", "qwen")
	e.afterWrite = nil
	if got := e.revisions()[0].Status.AuthorizedNamespaces; !slices.Equal(got, []string{"team-a"}) {
		t.Errorf("authorizedNamespaces = %v, want [team-a]", got)
	}
}

// team-a is still authorized from a cache that just went when another cache there binds the same revision. The bind
// finds nothing to write, and GC, which asked the API server just before the bind, revokes right after it.
func TestGCRacingABindOnAStaleAuthorizationKeepsTheNamespace(t *testing.T) {
	e := newEnv(t)
	e.apply(newCache("team-a", "old", qwen, ""))
	e.mustReconcile("team-a", "old")
	rev := e.cache("team-a", "old").Status.ResolvedRevision
	if err := e.c.Delete(e.ctx, e.cache("team-a", "old")); err != nil {
		t.Fatal(err)
	}
	e.apply(newCache("team-a", "new", qwen, ""))

	e.gc.APIReader = listHook{Reader: e.c, after: sync.OnceFunc(func() { e.mustReconcile("team-a", "new") })}
	e.sweep(rev)
	if got := e.cache("team-a", "new").Status.ResolvedRevision; got != rev {
		t.Fatalf("new cache resolved to %q, want %s", got, rev)
	}
	if got := e.revision(rev).Status.AuthorizedNamespaces; !slices.Equal(got, []string{"team-a"}) {
		t.Errorf("authorizedNamespaces = %v, want [team-a]", got)
	}
}

// listHook runs after each time a List returns.
type listHook struct {
	client.Reader
	after func()
}

func (h listHook) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	err := h.Reader.List(ctx, l, opts...)
	h.after()
	return err
}

// Once the origin refuses a cache, the cache keeps its revision for a while but no longer keeps its namespace
// authorized on it. Only another cache there that the origin still accepts does.
func TestARefusedCacheDoesNotKeepItsNamespaceAuthorized(t *testing.T) {
	for name, then := range map[string]func(t *testing.T, e *env){
		"the other cache is refused too": func(t *testing.T, e *env) {
			e.revoke("hf-token-2")
			e.mustReconcile("team-a", "llama-2")
		},
		"the other cache is deleted": func(t *testing.T, e *env) {
			if err := e.c.Delete(e.ctx, e.cache("team-a", "llama-2")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			second := tokenSecret("team-a", goodToken)
			second.Name = "hf-token-2"
			e.apply(tokenSecret("team-a", goodToken), second,
				newCache("team-a", "llama", gatedRepo, "hf-token"), newCache("team-a", "llama-2", gatedRepo, "hf-token-2"))
			e.mustReconcile("team-a", "llama")
			e.mustReconcile("team-a", "llama-2")
			rev := e.cache("team-a", "llama").Status.ResolvedRevision

			e.now = e.now.Add(RecheckInterval)
			e.revoke("hf-token")
			e.mustReconcile("team-a", "llama")
			e.sweep(rev)
			if got := e.revision(rev).Status.AuthorizedNamespaces; !slices.Equal(got, []string{"team-a"}) {
				t.Fatalf("authorizedNamespaces = %v, want [team-a] while llama-2 is accepted", got)
			}

			then(t, e)
			e.sweep(rev)
			if got := e.revision(rev).Status.AuthorizedNamespaces; len(got) != 0 {
				t.Errorf("authorizedNamespaces = %v, want team-a removed", got)
			}
			if got := e.cache("team-a", "llama").Status.ResolvedRevision; got != rev {
				t.Errorf("llama resolvedRevision = %q, want %s kept", got, rev)
			}
		})
	}
}

// revoke makes the token in team-a's Secret name one the hub refuses.
func (e *env) revoke(secret string) {
	e.t.Helper()
	var s corev1.Secret
	if err := e.c.Get(e.ctx, types.NamespacedName{Namespace: "team-a", Name: secret}, &s); err != nil {
		e.t.Fatal(err)
	}
	s.Data["token"] = []byte("hf_revoked")
	if err := e.c.Update(e.ctx, &s); err != nil {
		e.t.Fatal(err)
	}
}

// full binds a qwen cache in each of n namespaces and returns the revision they share. Its reconciler's status patches
// of a revision are refused, as the API server refuses them, when they carry more than MaxAuthorizedNamespaces; refused
// counts them.
func (e *env) full(n int) (rev string, refused *int) {
	e.t.Helper()
	refused = new(int)
	e.r.Client = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			if r, ok := obj.(*v1alpha1.ModelRevision); ok && len(r.Status.AuthorizedNamespaces) > v1alpha1.MaxAuthorizedNamespaces {
				*refused++
				return apierrors.NewInvalid(schema.GroupKind{Group: v1alpha1.GroupVersion.Group, Kind: "ModelRevision"}, r.Name, field.ErrorList{
					field.TooMany(field.NewPath("status", "authorizedNamespaces"), len(r.Status.AuthorizedNamespaces), v1alpha1.MaxAuthorizedNamespaces),
				})
			}
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
	})
	for i := range n {
		ns := fmt.Sprintf("team-%03d", i)
		e.apply(newCache(ns, "qwen", qwen, ""))
		e.mustReconcile(ns, "qwen")
	}
	return e.cache("team-000", "qwen").Status.ResolvedRevision, refused
}

// A revision holds at most MaxAuthorizedNamespaces namespaces. A cache in one more namespace says so in its status and
// waits, without a write the API server would refuse, while the namespaces already in keep the revision. It binds once
// one of them leaves.
func TestACacheWaitsWhileItsRevisionHasNoRoomForItsNamespace(t *testing.T) {
	e := newEnv(t)
	rev, refused := e.full(v1alpha1.MaxAuthorizedNamespaces)
	before := e.revision(rev).Status.AuthorizedNamespaces

	e.apply(newCache("team-late", "qwen", qwen, ""))
	for range 2 {
		if res, err := e.reconcile("team-late", "qwen"); err != nil || res.RequeueAfter != AccessRetryInterval {
			t.Fatalf("result %+v, err %v; want a quiet requeue after %v", res, err, AccessRetryInterval)
		}
	}
	c := e.cache("team-late", "qwen")
	if cond := resolved(t, c); cond.Status != metav1.ConditionFalse || cond.Reason != ReasonTooManyNamespaces || !strings.Contains(cond.Message, fmt.Sprint(v1alpha1.MaxAuthorizedNamespaces)) {
		t.Errorf("Resolved = %s/%s: %q, want False/%s naming the limit", cond.Status, cond.Reason, cond.Message, ReasonTooManyNamespaces)
	}
	if c.Status.ResolvedRevision != "" {
		t.Errorf("resolvedRevision = %q, want none while its namespace cannot use it", c.Status.ResolvedRevision)
	}
	if *refused != 0 {
		t.Errorf("%d writes refused, want none attempted", *refused)
	}
	if got := e.revision(rev).Status.AuthorizedNamespaces; !slices.Equal(got, before) {
		t.Errorf("authorizedNamespaces changed to %d entries, want the %d already in kept", len(got), len(before))
	}

	if err := e.c.Delete(e.ctx, e.cache("team-000", "qwen")); err != nil {
		t.Fatal(err)
	}
	e.sweep(rev)
	e.mustReconcile("team-late", "qwen")
	if c := e.cache("team-late", "qwen"); c.Status.ResolvedRevision != rev || resolved(t, c).Status != metav1.ConditionTrue {
		t.Errorf("after team-000 left: resolvedRevision %q, Resolved %s; want %s and True", c.Status.ResolvedRevision, resolved(t, c).Status, rev)
	}
	if got := e.revision(rev).Status.AuthorizedNamespaces; len(got) != v1alpha1.MaxAuthorizedNamespaces || !slices.Contains(got, "team-late") {
		t.Errorf("authorizedNamespaces has %d entries, team-late in it: %v; want %d with team-late", len(got), slices.Contains(got, "team-late"), v1alpha1.MaxAuthorizedNamespaces)
	}
}

// The last free place goes to another namespace between the read that found it and the write that would take it. The
// API server refuses the write once, and the next reconcile settles on TooManyNamespaces without writing again.
func TestACacheThatLosesTheLastPlaceStopsWriting(t *testing.T) {
	e := newEnv(t)
	rev, refused := e.full(v1alpha1.MaxAuthorizedNamespaces - 1)
	e.apply(newCache("team-late", "qwen", qwen, ""), newCache("team-rival", "qwen", qwen, ""))
	rival := true
	e.afterWrite = func() {
		if rival {
			rival = false
			e.mustReconcile("team-rival", "qwen")
		}
	}
	if _, err := e.reconcile("team-late", "qwen"); err == nil {
		t.Fatal("reconcile succeeded, want the refusal back")
	}
	e.afterWrite = nil
	if res, err := e.reconcile("team-late", "qwen"); err != nil || res.RequeueAfter != AccessRetryInterval {
		t.Fatalf("next reconcile: result %+v, err %v; want a quiet requeue after %v", res, err, AccessRetryInterval)
	}
	if c := e.cache("team-late", "qwen"); c.Status.ResolvedRevision != "" || resolved(t, c).Reason != ReasonTooManyNamespaces {
		t.Errorf("resolvedRevision %q, Resolved reason %s; want none and %s", c.Status.ResolvedRevision, resolved(t, c).Reason, ReasonTooManyNamespaces)
	}
	if *refused != 1 {
		t.Errorf("%d writes refused, want 1", *refused)
	}
	if got := e.revision(rev).Status.AuthorizedNamespaces; len(got) != v1alpha1.MaxAuthorizedNamespaces || !slices.Contains(got, "team-rival") {
		t.Errorf("authorizedNamespaces has %d entries; want %d with team-rival", len(got), v1alpha1.MaxAuthorizedNamespaces)
	}
}
