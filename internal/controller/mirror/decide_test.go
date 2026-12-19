package mirror

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
)

var t0 = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

const (
	revName  = "hf-0123456789abcdef"
	repoName = "Qwen/Qwen2.5-0.5B"
	ns       = "modelwarm-system"
)

var testConfig = Config{
	Location:       s3.Location{Bucket: "mirror", Prefix: "modelwarm"},
	Namespace:      ns,
	Image:          "registry.example/modelwarm/controller:v1",
	ServiceAccount: "modelwarm-mirror",
	HFEndpoint:     "https://huggingface.co",
}

func newRevision(authorized ...string) *v1alpha1.ModelRevision {
	return &v1alpha1.ModelRevision{
		ObjectMeta: metav1.ObjectMeta{Name: revName, UID: "rev-uid", Generation: 1},
		Spec: v1alpha1.ModelRevisionSpec{
			Source: v1alpha1.RevisionSource{HuggingFace: &v1alpha1.HuggingFaceCommit{Repo: repoName, Commit: strings.Repeat("a", 40)}},
			Files:  []v1alpha1.RevisionFile{{Path: "config.json", Size: 2, Digest: "gitsha1:" + strings.Repeat("b", 40)}},
		},
		Status: v1alpha1.ModelRevisionStatus{AuthorizedNamespaces: authorized},
	}
}

func withCondition(rev *v1alpha1.ModelRevision, status metav1.ConditionStatus, at time.Time) *v1alpha1.ModelRevision {
	rev.Status.Conditions = []metav1.Condition{{Type: ConditionMirrored, Status: status, Reason: "x", LastTransitionTime: metav1.NewTime(at)}}
	return rev
}

func jobIn(state batchv1.JobConditionType, at time.Time) *batchv1.Job {
	j := jobFor(testConfig, newRevision(), false)
	if state != "" {
		j.Status.Conditions = []batchv1.JobCondition{{Type: state, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"}}
		if state == batchv1.JobComplete {
			j.Status.CompletionTime = &metav1.Time{Time: at}
		}
	}
	return j
}

func tokenCache() *v1alpha1.ModelCache {
	return &v1alpha1.ModelCache{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "llm"},
		Spec: v1alpha1.ModelCacheSpec{Source: v1alpha1.ModelSource{HuggingFace: &v1alpha1.HuggingFaceSource{
			Repo: repoName, TokenSecretRef: &v1alpha1.SecretKeyRef{Name: "hf", Key: "token"},
		}}},
	}
}

func TestDecide(t *testing.T) {
	mirrored := newRevision("team-a")
	mirrored.Status.Mirror = &v1alpha1.Mirror{URI: "s3://mirror/modelwarm"}

	type want struct {
		create, withToken, deleteJob, deleteToken, err bool
		requeueAfter                                   time.Duration
		mirrored                                       metav1.ConditionStatus // "" for no condition
		mirrorURI                                      string
	}
	for _, tc := range []struct {
		name string
		o    observed
		want want
	}{
		{"already mirrored", observed{rev: mirrored, job: jobIn("", t0)}, want{mirrorURI: "s3://mirror/modelwarm"}},
		{"no namespace authorized yet", observed{rev: newRevision()}, want{}},
		{"public repo: create the job", observed{rev: newRevision("team-a")}, want{create: true, mirrored: metav1.ConditionUnknown}},
		{"gated repo: copy the token", observed{rev: newRevision("team-a"), cred: tokenCache()},
			want{create: true, withToken: true, mirrored: metav1.ConditionUnknown}},
		{"no named token can be read: no job", observed{rev: newRevision("team-a"), noToken: errors.New("gone")}, want{err: true}},
		{"job running: wait", observed{rev: withCondition(newRevision("team-a"), metav1.ConditionUnknown, t0), job: jobIn("", t0)},
			want{mirrored: metav1.ConditionUnknown}},
		{"job succeeded: record the mirror", observed{rev: newRevision("team-a"), job: jobIn(batchv1.JobComplete, t0.Add(-time.Minute))},
			want{deleteToken: true, mirrored: metav1.ConditionTrue, mirrorURI: "s3://mirror/modelwarm"}},
		{"job failed: record it and keep the job", observed{rev: withCondition(newRevision("team-a"), metav1.ConditionUnknown, t0), job: jobIn(batchv1.JobFailed, t0)},
			want{deleteToken: true, requeueAfter: RetryInterval, mirrored: metav1.ConditionFalse}},
		{"job failed and recorded: wait out the retry interval",
			observed{rev: withCondition(newRevision("team-a"), metav1.ConditionFalse, t0.Add(-4*time.Minute)), job: jobIn(batchv1.JobFailed, t0)},
			want{requeueAfter: RetryInterval - 4*time.Minute, mirrored: metav1.ConditionFalse}},
		{"job failed, interval over: delete the job",
			observed{rev: withCondition(newRevision("team-a"), metav1.ConditionFalse, t0.Add(-RetryInterval)), job: jobIn(batchv1.JobFailed, t0)},
			want{deleteJob: true, mirrored: metav1.ConditionFalse}},
		{"failed job gone early: wait out the interval",
			observed{rev: withCondition(newRevision("team-a"), metav1.ConditionFalse, t0.Add(-time.Minute))},
			want{requeueAfter: RetryInterval - time.Minute, mirrored: metav1.ConditionFalse}},
		{"interval over: retry",
			observed{rev: withCondition(newRevision("team-a"), metav1.ConditionFalse, t0.Add(-RetryInterval))},
			want{create: true, mirrored: metav1.ConditionUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.o.now = t0
			p := decide(testConfig, tc.o)
			if got := p.createJob != nil; got != tc.want.create {
				t.Errorf("createJob = %v, want %v", got, tc.want.create)
			}
			if p.copyToken != tc.want.withToken {
				t.Errorf("copyToken = %v, want %v", p.copyToken, tc.want.withToken)
			}
			if p.createJob != nil {
				hasVolume := len(p.createJob.Spec.Template.Spec.Volumes) == 1
				hasArg := slices.ContainsFunc(p.createJob.Spec.Template.Spec.Containers[0].Args, func(a string) bool { return strings.HasPrefix(a, "--token-file=") })
				if hasVolume != tc.want.withToken || hasArg != tc.want.withToken {
					t.Errorf("job mounts a token: volume %v, arg %v; want %v", hasVolume, hasArg, tc.want.withToken)
				}
			}
			if p.deleteJob != tc.want.deleteJob || p.deleteToken != tc.want.deleteToken {
				t.Errorf("deleteJob %v, deleteToken %v; want %v, %v", p.deleteJob, p.deleteToken, tc.want.deleteJob, tc.want.deleteToken)
			}
			if p.requeueAfter != tc.want.requeueAfter || (p.err != nil) != tc.want.err {
				t.Errorf("requeueAfter %v, err %v; want %v, an error %v", p.requeueAfter, p.err, tc.want.requeueAfter, tc.want.err)
			}
			cond := meta.FindStatusCondition(p.status.Conditions, ConditionMirrored)
			switch {
			case tc.want.mirrored == "" && cond != nil:
				t.Errorf("Mirrored = %s, want no condition", cond.Status)
			case tc.want.mirrored != "" && (cond == nil || cond.Status != tc.want.mirrored):
				t.Errorf("Mirrored = %+v, want %s", cond, tc.want.mirrored)
			}
			var uri string
			if p.status.Mirror != nil {
				uri = p.status.Mirror.URI
			}
			if uri != tc.want.mirrorURI {
				t.Errorf("status.mirror.uri = %q, want %q", uri, tc.want.mirrorURI)
			}
		})
	}
}

func TestDecideRecordsJobOutcome(t *testing.T) {
	done := t0.Add(-time.Minute)
	p := decide(testConfig, observed{rev: newRevision("team-a"), job: jobIn(batchv1.JobComplete, done), now: t0})
	if got := p.status.Mirror.VerifiedAt; got == nil || !got.Time.Equal(done) {
		t.Errorf("verifiedAt = %v, want the job's completion time %v", got, done)
	}

	p = decide(testConfig, observed{rev: newRevision("team-a"), job: jobIn(batchv1.JobFailed, t0), now: t0})
	cond := meta.FindStatusCondition(p.status.Conditions, ConditionMirrored)
	if cond.Reason != ReasonFailed || !strings.Contains(cond.Message, "BackoffLimitExceeded") || !strings.Contains(cond.Message, "mw-mirror-"+revName) {
		t.Errorf("failure condition = %s: %s", cond.Reason, cond.Message)
	}
}

func TestJobSpec(t *testing.T) {
	j := jobFor(testConfig, newRevision(), true)
	if j.Name != "mw-mirror-"+revName || j.Namespace != ns {
		t.Errorf("job %s/%s", j.Namespace, j.Name)
	}
	if o := j.OwnerReferences; len(o) != 1 || o[0].Kind != "ModelRevision" || o[0].UID != "rev-uid" || !*o[0].Controller {
		t.Errorf("owner references %+v", o)
	}
	pod := j.Spec.Template.Spec
	c := pod.Containers[0]
	wantArgs := []string{"mirror", "--revision=" + revName, "--bucket=mirror", "--prefix=modelwarm",
		"--hf-endpoint=https://huggingface.co", "--token-file=/var/run/secrets/modelwarm/hf/token"}
	if !slices.Equal(c.Args, wantArgs) || len(c.Command) != 0 {
		t.Errorf("command %q args %q, want the image's entrypoint with %q", c.Command, c.Args, wantArgs)
	}
	if pod.ServiceAccountName != "modelwarm-mirror" || pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("service account %q, restart policy %q", pod.ServiceAccountName, pod.RestartPolicy)
	}
	if !*pod.SecurityContext.RunAsNonRoot || !*c.SecurityContext.ReadOnlyRootFilesystem || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Error("the mirror container must run as non-root with a read-only root filesystem")
	}
	if c.Resources.Limits.Memory().IsZero() {
		t.Error("the mirror container has no memory limit")
	}
	if *j.Spec.BackoffLimit != 3 || j.Spec.TTLSecondsAfterFinished == nil || time.Duration(*j.Spec.TTLSecondsAfterFinished)*time.Second <= RetryInterval {
		t.Errorf("backoffLimit %d, ttl %v: a failed job must outlive the retry interval", *j.Spec.BackoffLimit, j.Spec.TTLSecondsAfterFinished)
	}
	if long := strings.Repeat("a", 63); len(JobName(long)) > 63 || JobName(long) == JobName(long[:62]) {
		t.Errorf("JobName(63 chars) = %s", JobName(long))
	}
}

func TestCredential(t *testing.T) {
	cache := func(ns, name, repo, resolved string, token bool) v1alpha1.ModelCache {
		c := v1alpha1.ModelCache{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec:       v1alpha1.ModelCacheSpec{Source: v1alpha1.ModelSource{HuggingFace: &v1alpha1.HuggingFaceSource{Repo: repo}}},
			Status:     v1alpha1.ModelCacheStatus{ResolvedRevision: resolved},
		}
		if token {
			c.Spec.Source.HuggingFace.TokenSecretRef = &v1alpha1.SecretKeyRef{Name: "hf", Key: "token"}
		}
		return c
	}
	rev := newRevision("team-a", "team-b")
	// The resolver keeps a refused cache's revision for a while, but its token no longer works.
	refused := cache("team-b", "a", repoName, revName, true)
	refused.Status.Conditions = []metav1.Condition{{Type: modelcache.ConditionResolved, Status: metav1.ConditionFalse, Reason: modelcache.ReasonUnauthorized}}
	for _, tc := range []struct {
		name   string
		caches []v1alpha1.ModelCache
		want   string
	}{
		{"public: no token anywhere", []v1alpha1.ModelCache{cache("team-a", "c", repoName, revName, false)}, ""},
		{"unauthorized namespace is skipped", []v1alpha1.ModelCache{cache("team-x", "c", repoName, revName, true)}, ""},
		{"other repo is skipped", []v1alpha1.ModelCache{cache("team-a", "c", "other/repo", "", true)}, ""},
		{"by namespace and name", []v1alpha1.ModelCache{cache("team-b", "a", repoName, "", true), cache("team-a", "z", repoName, "", true)}, "team-a/z team-b/a"},
		{"a cache resolved to the revision comes first", []v1alpha1.ModelCache{cache("team-a", "a", repoName, "", true), cache("team-b", "b", repoName, revName, true)}, "team-b/b team-a/a"},
		{"a cache the origin refused is skipped", []v1alpha1.ModelCache{refused, cache("team-b", "b", repoName, "", true)}, "team-b/b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, c := range credentials(rev, tc.caches) {
				got = append(got, c.Namespace+"/"+c.Name)
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("credentials = %q, want %q", got, tc.want)
			}
		})
	}
}

// Without a bucket no Job ever runs. Once a namespace is authorized, status.origin tells placement that nodes may
// fetch from the origin, naming the token Secret when an authorized namespace has a token.
func TestDecideOrigin(t *testing.T) {
	direct := Config{Namespace: ns}
	holding := func(rev *v1alpha1.ModelRevision) *v1alpha1.ModelRevision {
		rev.Status.Origin = &v1alpha1.Origin{CredentialsSecret: TokenSecretName(rev.Name)}
		return rev
	}
	type want struct {
		copyToken, deleteToken, err bool
		origin                      *v1alpha1.Origin
		requeueAfter                time.Duration
	}
	for _, tc := range []struct {
		name string
		o    observed
		want want
	}{
		{"no namespace authorized yet", observed{rev: newRevision()}, want{}},
		{"public repo", observed{rev: newRevision("team-a")}, want{origin: &v1alpha1.Origin{}}},
		{"gated repo: copy the token and recheck it daily", observed{rev: newRevision("team-a"), cred: tokenCache()},
			want{copyToken: true, origin: &v1alpha1.Origin{CredentialsSecret: TokenSecretName(revName)}, requeueAfter: TokenResyncInterval}},
		{"token cache gone: drop the copy", observed{rev: holding(newRevision("team-a"))},
			want{deleteToken: true, origin: &v1alpha1.Origin{}}},
		{"every namespace lost access: drop the copy and the origin", observed{rev: holding(newRevision())},
			want{deleteToken: true}},
		{"no named token can be read: drop the copy and the origin", observed{rev: holding(newRevision("team-a")), noToken: errors.New("gone")},
			want{deleteToken: true, err: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.o.now = t0
			p := decide(direct, tc.o)
			if p.createJob != nil || p.deleteJob {
				t.Errorf("createJob %v, deleteJob %v; want no Job without a bucket", p.createJob != nil, p.deleteJob)
			}
			got := want{copyToken: p.copyToken, deleteToken: p.deleteToken, err: p.err != nil, origin: p.status.Origin, requeueAfter: p.requeueAfter}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("plan %+v, want %+v", got, tc.want)
			}
			if c := meta.FindStatusCondition(p.status.Conditions, ConditionMirrored); c != nil {
				t.Errorf("Mirrored = %+v, want no condition", c)
			}
		})
	}
}

// Turning the mirror on clears status.origin, and a copy kept for nodes goes once the revision is mirrored.
func TestDecideMirrorClearsOrigin(t *testing.T) {
	rev := newRevision("team-a")
	rev.Status.Origin = &v1alpha1.Origin{CredentialsSecret: TokenSecretName(revName)}
	p := decide(testConfig, observed{rev: rev, cred: tokenCache(), now: t0})
	if p.status.Origin != nil || p.createJob == nil || !p.copyToken {
		t.Errorf("origin %+v, createJob %v, copyToken %v; want no origin and a Job with the token", p.status.Origin, p.createJob != nil, p.copyToken)
	}
	rev.Status.Mirror = &v1alpha1.Mirror{URI: "s3://mirror/modelwarm"}
	if p := decide(testConfig, observed{rev: rev, cred: tokenCache(), now: t0}); p.status.Origin != nil || !p.deleteToken {
		t.Errorf("mirrored: origin %+v, deleteToken %v; want no origin and the copy dropped", p.status.Origin, p.deleteToken)
	}
}
