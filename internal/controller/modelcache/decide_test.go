package modelcache

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
)

var t0 = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

func newCache(ns, name, repo string, tokenSecret string) *v1alpha1.ModelCache {
	c := &v1alpha1.ModelCache{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Generation: 1},
		Spec: v1alpha1.ModelCacheSpec{
			Source: v1alpha1.ModelSource{HuggingFace: &v1alpha1.HuggingFaceSource{
				Repo: repo, Revision: "main", Include: []string{"*.json", "*.safetensors"},
			}},
			RevisionPolicy: v1alpha1.RevisionPolicyPin,
			Placement:      v1alpha1.Placement{NodeSelector: map[string]string{}},
		},
	}
	if tokenSecret != "" {
		c.Spec.Source.HuggingFace.TokenSecretRef = &v1alpha1.SecretKeyRef{Name: tokenSecret, Key: "token"}
	}
	return c
}

func testManifest(t *testing.T, seed string) manifest.Manifest {
	t.Helper()
	sha := manifest.SHA256.NewHasher(0)
	sha.Write([]byte(seed))
	git := manifest.GitSHA1.NewHasher(2)
	git.Write([]byte(seed[:2]))
	m, err := manifest.New([]manifest.File{
		{Path: "model.safetensors", Size: 1000, Digest: sha.Digest()},
		{Path: "config.json", Size: 2, Digest: git.Digest()},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDecide(t *testing.T) {
	m := testManifest(t, "weights-a")
	name := RevisionName(qwen, qwenCommit, []string{"*.json", "*.safetensors"})
	ok := resolution{commit: qwenCommit, manifest: m}
	stored := func(m manifest.Manifest, authorized ...string) *v1alpha1.ModelRevision {
		return &v1alpha1.ModelRevision{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.ModelRevisionSpec{
				Source:         v1alpha1.RevisionSource{HuggingFace: &v1alpha1.HuggingFaceCommit{Repo: qwen, Commit: qwenCommit}},
				Files:          revisionFiles(m),
				ManifestDigest: m.Digest().String(),
			},
			Status: v1alpha1.ModelRevisionStatus{AuthorizedNamespaces: authorized},
		}
	}
	bound := func(c *v1alpha1.ModelCache) {
		c.Status = v1alpha1.ModelCacheStatus{ResolvedRevision: "hf-old", Commit: qwenCommit, TotalBytes: 5}
	}
	// falseFor is bound, with the Resolved condition False with reason since d ago.
	falseFor := func(reason string, d time.Duration) func(*v1alpha1.ModelCache) {
		return func(c *v1alpha1.ModelCache) {
			bound(c)
			c.Status.Conditions = []metav1.Condition{{Type: ConditionResolved, Status: metav1.ConditionFalse, Reason: reason,
				LastTransitionTime: metav1.NewTime(t0.Add(-d))}}
		}
	}
	unauthorized := fmt.Errorf("%w: HTTP 401", source.ErrUnauthorized)
	notFound := fmt.Errorf("%w: HTTP 404", source.ErrNotFound)

	type want struct {
		create                 bool
		authorize, deauthorize string
		resolved               string
		totalBytes             int64
		reason                 string
		backoff                bool
		requeueAfter           time.Duration
	}
	for _, tc := range []struct {
		name     string
		prior    func(*v1alpha1.ModelCache)
		res      resolution
		existing *v1alpha1.ModelRevision
		shared   bool
		want     want
	}{
		{name: "first resolve creates the revision and authorizes", res: ok,
			want: want{create: true, authorize: name, resolved: name, totalBytes: m.Size(), reason: ReasonResolved, requeueAfter: RecheckInterval}},
		{name: "second namespace joins the existing revision", res: ok, existing: stored(m, "other"),
			want: want{authorize: name, resolved: name, totalBytes: m.Size(), reason: ReasonResolved, requeueAfter: RecheckInterval}},
		{name: "already authorized writes nothing to the revision", res: ok, existing: stored(m, "team-a"),
			want: want{resolved: name, totalBytes: m.Size(), reason: ReasonResolved, requeueAfter: RecheckInterval}},
		{name: "revision with other content is never bound", prior: bound, res: ok, existing: stored(testManifest(t, "weights-b")),
			want: want{resolved: "hf-old", totalBytes: 5, reason: ReasonError, backoff: true}},
		{name: "unauthorized before any binding", res: resolution{err: unauthorized},
			want: want{reason: ReasonUnauthorized, requeueAfter: AccessRetryInterval}},
		{name: "unauthorized revokes the namespace and keeps the binding", prior: bound, res: resolution{err: unauthorized},
			want: want{deauthorize: "hf-old", resolved: "hf-old", totalBytes: 5, reason: ReasonUnauthorized, requeueAfter: AccessRetryInterval}},
		{name: "unauthorized keeps a revision another cache here still holds", prior: bound, res: resolution{err: unauthorized}, shared: true,
			want: want{resolved: "hf-old", totalBytes: 5, reason: ReasonUnauthorized, requeueAfter: AccessRetryInterval}},
		{name: "not found revokes the namespace and keeps the binding", prior: bound, res: resolution{err: notFound},
			want: want{deauthorize: "hf-old", resolved: "hf-old", totalBytes: 5, reason: ReasonNotFound, requeueAfter: AccessRetryInterval}},
		{name: "unauthorized for less than the recheck interval keeps the binding", prior: falseFor(ReasonUnauthorized, RecheckInterval-time.Second), res: resolution{err: unauthorized},
			want: want{deauthorize: "hf-old", resolved: "hf-old", totalBytes: 5, reason: ReasonUnauthorized, requeueAfter: AccessRetryInterval}},
		{name: "unauthorized for the recheck interval drops the binding", prior: falseFor(ReasonUnauthorized, RecheckInterval), res: resolution{err: unauthorized},
			want: want{deauthorize: "hf-old", reason: ReasonUnauthorized, requeueAfter: AccessRetryInterval}},
		// The grace runs from the first refusal. An outage before it is not a refusal.
		{name: "unauthorized after a day of errors keeps the binding", prior: falseFor(ReasonError, 25*time.Hour), res: resolution{err: unauthorized},
			want: want{deauthorize: "hf-old", resolved: "hf-old", totalBytes: 5, reason: ReasonUnauthorized, requeueAfter: AccessRetryInterval}},
		{name: "not found after a day of rate limits keeps the binding", prior: falseFor(ReasonRateLimited, 25*time.Hour), res: resolution{err: notFound},
			want: want{deauthorize: "hf-old", resolved: "hf-old", totalBytes: 5, reason: ReasonNotFound, requeueAfter: AccessRetryInterval}},
		{name: "not found after a day of unauthorized drops the binding", prior: falseFor(ReasonUnauthorized, RecheckInterval), res: resolution{err: notFound},
			want: want{deauthorize: "hf-old", reason: ReasonNotFound, requeueAfter: AccessRetryInterval}},
		{name: "include matching nothing is not found", res: resolution{commit: qwenCommit},
			want: want{reason: ReasonNotFound, requeueAfter: AccessRetryInterval}},
		{name: "rate limit with Retry-After keeps the binding and waits", prior: bound,
			res:  resolution{err: &source.RetryableError{Err: errors.New("HTTP 429"), After: 7 * time.Second}},
			want: want{resolved: "hf-old", totalBytes: 5, reason: ReasonRateLimited, requeueAfter: 7 * time.Second}},
		{name: "rate limit without Retry-After backs off", res: resolution{err: &source.RetryableError{Err: errors.New("HTTP 503")}},
			want: want{reason: ReasonRateLimited, backoff: true}},
		{name: "other error keeps the binding and backs off", prior: bound, res: resolution{err: errors.New("dial tcp: i/o timeout")},
			want: want{resolved: "hf-old", totalBytes: 5, reason: ReasonError, backoff: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache("team-a", "qwen", qwen, "")
			c.Generation = 3
			if tc.prior != nil {
				tc.prior(c)
			}
			p := decide(observed{cache: c, res: tc.res, existing: tc.existing, shared: tc.shared, now: t0})
			got := want{
				create: p.create != nil, authorize: p.authorize, deauthorize: p.deauthorize,
				resolved: p.status.ResolvedRevision, totalBytes: p.status.TotalBytes,
				backoff: p.err != nil, requeueAfter: p.requeueAfter,
			}
			cond := meta.FindStatusCondition(p.status.Conditions, ConditionResolved)
			if cond == nil {
				t.Fatal("no Resolved condition")
			}
			got.reason = cond.Reason
			if got != tc.want {
				t.Errorf("plan = %+v\nwant   %+v", got, tc.want)
			}
			if wantTrue := tc.want.reason == ReasonResolved; (cond.Status == metav1.ConditionTrue) != wantTrue {
				t.Errorf("Resolved status = %s, reason %s", cond.Status, cond.Reason)
			}
			if p.status.ObservedGeneration != 3 || cond.ObservedGeneration != 3 {
				t.Errorf("observedGeneration = %d, condition %d, want 3", p.status.ObservedGeneration, cond.ObservedGeneration)
			}
			if c.Status.Commit != "" && p.status.Commit != c.Status.Commit {
				t.Errorf("commit = %q, want the pinned %q kept", p.status.Commit, c.Status.Commit)
			}
			if p.create != nil {
				if p.create.Name != name {
					t.Errorf("created %s, want %s", p.create.Name, name)
				}
				if _, err := p.create.Spec.Manifest(); err != nil {
					t.Errorf("created spec does not verify: %v", err)
				}
			}
		})
	}
}

// Each resolve starts from the status the one before wrote: a day of errors, then the origin refuses for a day.
func TestUnbindGraceRunsFromTheFirstRefusal(t *testing.T) {
	c := newCache("team-a", "qwen", qwen, "")
	c.Status = v1alpha1.ModelCacheStatus{ResolvedRevision: "hf-old", Commit: qwenCommit, TotalBytes: 5, Conditions: []metav1.Condition{{
		Type: ConditionResolved, Status: metav1.ConditionFalse, Reason: ReasonError, LastTransitionTime: metav1.NewTime(t0.Add(-25 * time.Hour)),
	}}}
	unauthorized := resolution{err: fmt.Errorf("%w: HTTP 401", source.ErrUnauthorized)}
	for _, step := range []struct {
		at       time.Time
		resolved string
	}{
		{t0, "hf-old"},
		{t0.Add(RecheckInterval - time.Second), "hf-old"},
		{t0.Add(RecheckInterval), ""},
	} {
		p := decide(observed{cache: c, res: unauthorized, now: step.at})
		if p.status.ResolvedRevision != step.resolved {
			t.Fatalf("at %s, resolvedRevision = %q, want %q", step.at.Sub(t0), p.status.ResolvedRevision, step.resolved)
		}
		c.Status = p.status
	}
}

func TestRefPinsTheFirstCommit(t *testing.T) {
	c := newCache("team-a", "qwen", qwen, "")
	if got := ref(c); got != "main" {
		t.Errorf("unresolved ref = %q, want the spec revision", got)
	}
	c.Status.Commit = strings.Repeat("a", 40)
	if got := ref(c); got != c.Status.Commit {
		t.Errorf("pinned ref = %q, want %q", got, c.Status.Commit)
	}
}
