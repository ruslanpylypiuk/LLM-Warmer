package mirror

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
)

// nodeNs holds what agents read: the token copies in direct mode.
const nodeNs = "modelwarm-system-node"

type env struct {
	t   *testing.T
	ctx context.Context
	c   client.Client
	r   *Reconciler
	now time.Time
	// secretDeletes counts the Secret deletes sent, found or not, by namespace. mu guards it.
	mu            sync.Mutex
	secretDeletes map[string]int
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	cfg := testConfig
	cfg.NodeNamespace = nodeNs
	return newEnvWith(t, cfg, objs...)
}

func newEnvWith(t *testing.T, cfg Config, objs ...client.Object) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: context.Background(), now: t0, secretDeletes: map[string]int{}}
	e.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.ModelRevision{}, &batchv1.Job{}).
		WithInterceptorFuncs(interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				e.mu.Lock()
				e.secretDeletes[obj.GetNamespace()]++
				e.mu.Unlock()
			}
			return c.Delete(ctx, obj, opts...)
		}}).Build()
	e.r = &Reconciler{Client: e.c, APIReader: e.c, Config: cfg, Now: func() time.Time { return e.now }}
	return e
}

func (e *env) reconcile() ctrl.Result {
	e.t.Helper()
	res, err := e.r.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: revName}})
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *env) revision() *v1alpha1.ModelRevision {
	e.t.Helper()
	var rev v1alpha1.ModelRevision
	if err := e.c.Get(e.ctx, types.NamespacedName{Name: revName}, &rev); err != nil {
		e.t.Fatal(err)
	}
	return &rev
}

func (e *env) mirrored() *metav1.Condition {
	e.t.Helper()
	return meta.FindStatusCondition(e.revision().Status.Conditions, ConditionMirrored)
}

// job returns the mirror Job, or nil.
func (e *env) job() *batchv1.Job {
	e.t.Helper()
	var j batchv1.Job
	err := e.c.Get(e.ctx, types.NamespacedName{Namespace: ns, Name: JobName(revName)}, &j)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return &j
}

// finish marks the Job the way the Job controller does.
func (e *env) finish(state batchv1.JobConditionType) {
	e.t.Helper()
	j := e.job()
	j.Status.Conditions = []batchv1.JobCondition{{Type: state, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"}}
	if state == batchv1.JobComplete {
		j.Status.CompletionTime = &metav1.Time{Time: e.now}
	}
	if err := e.c.Status().Update(e.ctx, j); err != nil {
		e.t.Fatal(err)
	}
}

// tokenSecret returns the revision's token copy in namespace, or nil.
func (e *env) tokenSecret(namespace string) *corev1.Secret {
	e.t.Helper()
	var s corev1.Secret
	err := e.c.Get(e.ctx, types.NamespacedName{Namespace: namespace, Name: TokenSecretName(revName)}, &s)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return &s
}

// staleCopy is a token copy that a direct-mode controller, or one older than the node namespace, left in namespace.
func staleCopy(namespace string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: TokenSecretName(revName)}, Data: map[string][]byte{TokenKey: []byte("hf_old")}}
}

// The Job reads the token in the controller's namespace. A copy kept for nodes before the mirror was turned on goes
// at once: with the mirror on, agents may not read Secrets.
func TestGatedRevisionIsMirroredWithACopiedToken(t *testing.T) {
	src := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "hf"}, Data: map[string][]byte{"token": []byte("hf_good")}}
	e := newEnv(t, newRevision("team-a"), tokenCache(), src, staleCopy(nodeNs))

	e.reconcile()
	if e.tokenSecret(nodeNs) != nil {
		t.Error("the copy kept for nodes is still in the node namespace")
	}
	j := e.job()
	if j == nil {
		t.Fatal("no mirror job")
	}
	if len(j.Spec.Template.Spec.Volumes) != 1 || j.Spec.Template.Spec.Volumes[0].Secret.SecretName != TokenSecretName(revName) {
		t.Errorf("job volumes %+v, want the token Secret", j.Spec.Template.Spec.Volumes)
	}
	s := e.tokenSecret(ns)
	if s == nil || string(s.Data[TokenKey]) != "hf_good" {
		t.Fatalf("token secret %+v, want a copy of team-a/hf in %s", s, ns)
	}
	if o := s.OwnerReferences; len(o) != 1 || o[0].Name != revName {
		t.Errorf("token secret owners %+v, want the revision", o)
	}
	if c := e.mirrored(); c == nil || c.Status != metav1.ConditionUnknown || c.Reason != ReasonMirroring {
		t.Errorf("Mirrored = %+v, want Unknown/Mirroring", c)
	}

	e.now = e.now.Add(3 * time.Minute)
	e.finish(batchv1.JobComplete)
	e.reconcile()
	rev := e.revision()
	if m := rev.Status.Mirror; m == nil || m.URI != "s3://mirror/modelwarm" || m.VerifiedAt == nil || !m.VerifiedAt.Time.Equal(e.now) {
		t.Errorf("status.mirror = %+v, want s3://mirror/modelwarm verified at %v", m, e.now)
	}
	if c := e.mirrored(); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Mirrored = %+v, want True", c)
	}
	if e.tokenSecret(ns) != nil {
		t.Error("token secret kept after the job finished")
	}
	if got := rev.Status.AuthorizedNamespaces; len(got) != 1 || got[0] != "team-a" {
		t.Errorf("authorizedNamespaces = %v, want it untouched", got)
	}

	before := e.revision().ResourceVersion
	e.reconcile()
	if e.revision().ResourceVersion != before {
		t.Error("a mirrored revision was written again")
	}
}

func TestFailedJobIsRetriedAfterTheInterval(t *testing.T) {
	e := newEnv(t, newRevision("team-a"))
	e.reconcile()
	if j := e.job(); j == nil || len(j.Spec.Template.Spec.Volumes) != 0 {
		t.Fatalf("job %+v, want one without a token", j)
	}
	if e.tokenSecret(ns) != nil || e.tokenSecret(nodeNs) != nil {
		t.Error("a public revision got a token secret")
	}

	e.finish(batchv1.JobFailed)
	if res := e.reconcile(); res.RequeueAfter != RetryInterval {
		t.Errorf("requeueAfter = %v, want %v", res.RequeueAfter, RetryInterval)
	}
	if c := e.mirrored(); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonFailed {
		t.Errorf("Mirrored = %+v, want False/Failed", c)
	}
	if e.job() == nil {
		t.Error("the failed job was deleted before the retry interval")
	}

	e.now = e.now.Add(RetryInterval)
	e.reconcile()
	if e.job() != nil {
		t.Fatal("the failed job was not deleted after the retry interval")
	}
	e.reconcile()
	if j := e.job(); j == nil || len(j.Status.Conditions) != 0 {
		t.Fatalf("job %+v, want a new one", j)
	}
	if c := e.mirrored(); c == nil || c.Status != metav1.ConditionUnknown {
		t.Errorf("Mirrored = %+v, want Unknown for the new attempt", c)
	}
}

func TestRevisionWithoutAuthorizedNamespaceWaits(t *testing.T) {
	e := newEnv(t, newRevision())
	e.reconcile()
	if e.job() != nil || e.mirrored() != nil {
		t.Error("a revision no namespace may use was mirrored")
	}
}

// Without a bucket, nodes read the origin: the token is copied for them into the node namespace and kept, follows a
// rotation of its source, and goes when no authorized cache names one. A copy that an older controller kept in its own
// namespace, where agents could create pods as any service account, goes at once.
func TestDirectModeKeepsTheTokenForNodes(t *testing.T) {
	src := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "hf"}, Data: map[string][]byte{"token": []byte("hf_good")}}
	cache := tokenCache()
	e := newEnvWith(t, Config{Namespace: ns, NodeNamespace: nodeNs}, newRevision("team-a"), cache, src, staleCopy(ns))

	if res := e.reconcile(); res.RequeueAfter != TokenResyncInterval {
		t.Errorf("requeueAfter = %v, want %v", res.RequeueAfter, TokenResyncInterval)
	}
	s := e.tokenSecret(nodeNs)
	if s == nil || string(s.Data[TokenKey]) != "hf_good" {
		t.Fatalf("token secret %+v, want a copy of team-a/hf in %s", s, nodeNs)
	}
	if e.tokenSecret(ns) != nil {
		t.Errorf("a token copy is still in %s", ns)
	}
	if o := s.OwnerReferences; len(o) != 1 || o[0].Name != revName {
		t.Errorf("token secret owners %+v, want the revision", o)
	}
	if o := e.revision().Status.Origin; o == nil || o.CredentialsSecret != TokenSecretName(revName) {
		t.Errorf("status.origin = %+v, want it to name %s", o, TokenSecretName(revName))
	}
	if e.job() != nil || e.mirrored() != nil {
		t.Error("a mirror Job ran, or Mirrored was set, without a bucket")
	}

	src.Data["token"] = []byte("hf_rotated")
	if err := e.c.Update(e.ctx, src); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	if got := string(e.tokenSecret(nodeNs).Data[TokenKey]); got != "hf_rotated" {
		t.Errorf("copy holds %q after the source rotated, want hf_rotated", got)
	}

	if err := e.c.Delete(e.ctx, cache); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	if e.tokenSecret(nodeNs) != nil {
		t.Error("token copy kept after its cache went")
	}
	if o := e.revision().Status.Origin; o == nil || o.CredentialsSecret != "" {
		t.Errorf("status.origin = %+v, want set with no Secret", o)
	}
}

// A pass deletes the other mode's token copy only the first time this process sees the revision: a public revision's
// passes sent one delete each before. A restart, which a mode switch is, and a revision made again under its name each
// delete it once more, so a copy left by the other mode goes.
func TestStaleCopyIsDeletedOncePerProcess(t *testing.T) {
	cfg := Config{Namespace: ns, NodeNamespace: nodeNs}
	e := newEnvWith(t, cfg, newRevision("team-a"), staleCopy(ns))
	for range 3 {
		e.reconcile()
	}
	if e.tokenSecret(ns) != nil || e.secretDeletes[ns] != 1 {
		t.Errorf("after 3 passes, copy in %s %v and %d deletes there, want it gone with 1", ns, e.tokenSecret(ns), e.secretDeletes[ns])
	}

	// A copy the other mode left after this process swept, as an older leader that had not stopped could, stays until
	// the restart.
	if err := e.c.Create(e.ctx, staleCopy(ns)); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	if e.tokenSecret(ns) == nil {
		t.Fatal("the process swept the revision twice")
	}
	e.r = &Reconciler{Client: e.c, APIReader: e.c, Config: cfg, Now: e.r.Now}
	e.reconcile()
	if e.tokenSecret(ns) != nil {
		t.Error("the stale copy is still there after a restart")
	}

	rev := e.revision()
	if err := e.c.Delete(e.ctx, rev); err != nil {
		t.Fatal(err)
	}
	if _, err := e.r.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: revName}}); err != nil {
		t.Fatal(err)
	}
	again := newRevision("team-a")
	again.UID = "rev-uid-2"
	if err := e.c.Create(e.ctx, again); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Create(e.ctx, staleCopy(ns)); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	if e.tokenSecret(ns) != nil {
		t.Error("the stale copy of a revision made again under its name is still there")
	}
}

// Revisions of one gated repo reconciled at once each get their own token copy, from the one cache, and their own
// status, and each sweeps the other mode's namespace once.
func TestRevisionsReconcileAtOnce(t *testing.T) {
	objs := []client.Object{tokenCache(), tokenIn("team-a", "hf_good")}
	var names []string
	for i := range 8 {
		rev := newRevision("team-a")
		rev.Name, rev.UID = fmt.Sprintf("%s-%d", revName, i), types.UID(fmt.Sprintf("rev-uid-%d", i))
		names = append(names, rev.Name)
		objs = append(objs, rev)
	}
	e := newEnvWith(t, Config{Namespace: ns, NodeNamespace: nodeNs}, objs...)
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			_, errs[i] = e.r.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		})
	}
	wg.Wait()
	for i, name := range names {
		if errs[i] != nil {
			t.Errorf("%s: %v", name, errs[i])
		}
		var s corev1.Secret
		if err := e.c.Get(e.ctx, types.NamespacedName{Namespace: nodeNs, Name: TokenSecretName(name)}, &s); err != nil || string(s.Data[TokenKey]) != "hf_good" {
			t.Errorf("%s: token copy %v, %v; want hf_good", name, s.Data, err)
		}
		var rev v1alpha1.ModelRevision
		if err := e.c.Get(e.ctx, types.NamespacedName{Name: name}, &rev); err != nil || rev.Status.Origin == nil || rev.Status.Origin.CredentialsSecret != TokenSecretName(name) {
			t.Errorf("%s: status.origin %+v, %v; want it to name its own copy", name, rev.Status.Origin, err)
		}
	}
	if e.secretDeletes[ns] != len(names) {
		t.Errorf("%d deletes in %s, want one a revision", e.secretDeletes[ns], ns)
	}
}

func (e *env) reconcileErr() error {
	e.t.Helper()
	_, err := e.r.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: revName}})
	return err
}

// cacheIn is tokenCache in namespace, naming the Secret hf, key token, there.
func cacheIn(namespace string) *v1alpha1.ModelCache {
	c := tokenCache()
	c.Namespace = namespace
	return c
}

func tokenIn(namespace, token string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "hf"}, Data: map[string][]byte{"token": []byte(token)}}
}

// A cache whose Secret is gone, or lacks its key, has no token to lend, so the copy comes from the next authorized
// cache.
func TestDirectModeFallsBackToAnotherToken(t *testing.T) {
	noKey := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "hf"}, Data: map[string][]byte{"other": []byte("x")}}
	good := tokenIn("team-c", "hf_c")
	e := newEnvWith(t, Config{Namespace: ns, NodeNamespace: nodeNs}, newRevision("team-a", "team-b", "team-c"),
		cacheIn("team-a"), cacheIn("team-b"), cacheIn("team-c"), noKey, good)

	if err := e.reconcileErr(); err != nil {
		t.Fatalf("reconcile: %v; want the token of team-c", err)
	}
	if s := e.tokenSecret(nodeNs); s == nil || string(s.Data[TokenKey]) != "hf_c" {
		t.Fatalf("token copy %+v, want team-c's token", s)
	}
	if o := e.revision().Status.Origin; o == nil || o.CredentialsSecret != TokenSecretName(revName) {
		t.Errorf("status.origin = %+v, want it to name the copy", o)
	}
}

// Once no cache's token can be read, the copy goes and placement waits: nodes must not fetch a gated revision without
// one.
func TestDirectModeDropsTheCopyWhenNoTokenIsLeft(t *testing.T) {
	src := tokenIn("team-a", "hf_a")
	e := newEnvWith(t, Config{Namespace: ns, NodeNamespace: nodeNs}, newRevision("team-a"), cacheIn("team-a"), src)
	e.reconcile()
	if err := e.c.Delete(e.ctx, src); err != nil {
		t.Fatal(err)
	}
	err := e.reconcileErr()
	t.Logf("reconcile with no readable token: %v", err)
	if err == nil {
		t.Error("no error reported when no cache's token can be read")
	}
	if e.tokenSecret(nodeNs) != nil {
		t.Error("token copy kept after no cache's token can be read")
	}
	if o := e.revision().Status.Origin; o != nil {
		t.Errorf("status.origin = %+v, want none, so placement waits", o)
	}
}

// The mirror Job takes the token of the next authorized cache too, and does not start while none can be read.
func TestMirrorJobFallsBackToAnotherToken(t *testing.T) {
	e := newEnv(t, newRevision("team-a", "team-b"), cacheIn("team-a"), cacheIn("team-b"), tokenIn("team-b", "hf_b"))
	if err := e.reconcileErr(); err != nil {
		t.Fatalf("reconcile: %v; want the token of team-b", err)
	}
	if j := e.job(); j == nil || len(j.Spec.Template.Spec.Volumes) != 1 {
		t.Fatalf("job %+v, want one that reads the token", j)
	}
	if s := e.tokenSecret(ns); s == nil || string(s.Data[TokenKey]) != "hf_b" {
		t.Errorf("token copy %+v, want team-b's token", s)
	}

	e = newEnv(t, newRevision("team-a"), cacheIn("team-a"))
	if err := e.reconcileErr(); err == nil {
		t.Error("no error reported when no cache's token can be read")
	}
	if e.job() != nil {
		t.Error("a mirror Job started without the token its cache names")
	}
}

// A read that fails for another reason than a missing Secret may pass, so it changes nothing and is retried.
func TestTokenReadErrorKeepsTheCopy(t *testing.T) {
	cfg := Config{Namespace: ns, NodeNamespace: nodeNs}
	e := newEnvWith(t, cfg, newRevision("team-a"), cacheIn("team-a"), tokenIn("team-a", "hf_a"))
	e.reconcile()
	e.r.APIReader = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Namespace == "team-a" {
				return apierrors.NewServiceUnavailable("etcd is down")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	if err := e.reconcileErr(); err == nil {
		t.Error("no error when the token could not be read")
	}
	if s := e.tokenSecret(nodeNs); s == nil || string(s.Data[TokenKey]) != "hf_a" {
		t.Errorf("token copy %+v, want it kept", s)
	}
	if o := e.revision().Status.Origin; o == nil || o.CredentialsSecret == "" {
		t.Errorf("status.origin = %+v, want it kept", o)
	}
}

func requestNames(reqs []reconcile.Request) []string {
	var names []string
	for _, r := range reqs {
		names = append(names, r.Name)
	}
	slices.Sort(names)
	return names
}

// A cache that names a token may lend it to any revision of its repo, so its events reach each of them. A cache
// without a token lends none.
func TestCacheEventsReachTheRevisionsOfItsRepo(t *testing.T) {
	sibling := newRevision("team-a")
	sibling.Name = "hf-sibling"
	other := newRevision("team-a")
	other.Name, other.Spec.Source.HuggingFace.Repo = "hf-other", "other/repo"
	e := newEnvWith(t, Config{Namespace: ns, NodeNamespace: nodeNs}, newRevision("team-a"), sibling, other)

	if got, want := requestNames(e.r.revisionsOf(e.ctx, tokenCache())), []string{revName, "hf-sibling"}; !slices.Equal(got, want) {
		t.Errorf("a cache's event reaches %v, want %v", got, want)
	}
	public := tokenCache()
	public.Spec.Source.HuggingFace.TokenSecretRef = nil
	if got := e.r.revisionsOf(e.ctx, public); len(got) != 0 {
		t.Errorf("a cache without a token reaches %v, want none", requestNames(got))
	}
}

// Placement writes node counts to a cache often, and those do not change whose token is copied.
func TestCacheUpdatesThatCanChangeTheToken(t *testing.T) {
	old := tokenCache()
	old.Generation = 1
	for _, tc := range []struct {
		name   string
		change func(*v1alpha1.ModelCache)
		want   bool
	}{
		{"node counts", func(c *v1alpha1.ModelCache) { c.Status.Nodes = v1alpha1.NodeCounts{Desired: 3, Ready: 1} }, false},
		{"another token Secret", func(c *v1alpha1.ModelCache) {
			c.Generation++
			c.Spec.Source.HuggingFace.TokenSecretRef.Name = "hf-2"
		}, true},
		{"refused by the origin", func(c *v1alpha1.ModelCache) {
			c.Status.Conditions = []metav1.Condition{{Type: modelcache.ConditionResolved, Status: metav1.ConditionFalse, Reason: modelcache.ReasonUnauthorized}}
		}, true},
		{"being deleted", func(c *v1alpha1.ModelCache) { c.DeletionTimestamp = &metav1.Time{Time: t0} }, true},
		{"resolved to the revision", func(c *v1alpha1.ModelCache) { c.Status.ResolvedRevision = revName }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := old.DeepCopy()
			tc.change(updated)
			if got := lenderChanged.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}); got != tc.want {
				t.Errorf("passes = %v, want %v", got, tc.want)
			}
		})
	}
}
