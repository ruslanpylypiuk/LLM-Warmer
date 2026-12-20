// Package modelcache turns each ModelCache into a pinned ModelRevision shared across namespaces, and lets a
// namespace use that revision only after it proved origin access with its own token.
package modelcache

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
)

const (
	ConditionResolved = "Resolved"

	ReasonResolved     = "Resolved"
	ReasonUnauthorized = "Unauthorized"
	ReasonNotFound     = "NotFound"
	ReasonRateLimited  = "RateLimited"
	ReasonError        = "Error"
	// ReasonTooManyNamespaces says the revision is already authorized for v1alpha1.MaxAuthorizedNamespaces other
	// namespaces, so this one cannot be added.
	ReasonTooManyNamespaces = "TooManyNamespaces"
)

// RecheckInterval is how often a resolved cache proves its access to the origin again.
const RecheckInterval = 24 * time.Hour

// AccessRetryInterval paces retries after Unauthorized, NotFound or TooManyNamespaces. Only the user can fix those (a
// token, a repo name, a cache in another namespace), and Secrets are deliberately not watched, so a fast back-off would
// just hammer the origin.
const AccessRetryInterval = 10 * time.Minute

// resolution is what the origin said about one cache, asked with that cache's own token.
type resolution struct {
	commit   string
	manifest manifest.Manifest
	err      error
}

// observed is everything decide reads.
type observed struct {
	cache *v1alpha1.ModelCache
	res   resolution
	// existing is the revision res resolves to, nil when it does not exist yet or res failed.
	existing *v1alpha1.ModelRevision
	// shared is true when another cache in this namespace holds cache.Status.ResolvedRevision.
	shared bool
	now    time.Time
}

// plan is the writes for one reconcile, applied in field order: create, deauthorize, status, authorize. Status comes
// before authorize so that a namespace is authorized only once a cache in it names the revision, which is what
// GC keeps it authorized for.
type plan struct {
	create      *v1alpha1.ModelRevision
	deauthorize string // revision to remove the cache's namespace from
	status      v1alpha1.ModelCacheStatus
	authorize   string // revision to add the cache's namespace to
	// err, when set, makes the reconciler back off through the workqueue's rate limiter. Otherwise it requeues
	// after requeueAfter.
	err          error
	requeueAfter time.Duration
}

// ref is the revision to ask the origin for. Under Pin, the only policy, a cache keeps the commit it first
// resolved to, so a branch that moves later does not change it. The CRD makes repo, revision and include immutable,
// so the commit always belongs to the spec.
func ref(c *v1alpha1.ModelCache) string {
	if c.Status.Commit != "" {
		return c.Status.Commit
	}
	return c.Spec.Source.HuggingFace.Revision
}

// holds reports whether c keeps its namespace authorized on the revision called rev: c is not being deleted, its
// status names rev, and the origin did not refuse its last resolve. GC takes a revision away from every namespace in
// which no cache holds it.
func holds(c *v1alpha1.ModelCache, rev string) bool {
	return c.DeletionTimestamp.IsZero() && c.Status.ResolvedRevision == rev && !LostAccess(&c.Status)
}

// LostAccess reports whether the origin refused the cache's last resolve, with Unauthorized or NotFound. Its token, if
// it has one, is no good for the repo.
func LostAccess(st *v1alpha1.ModelCacheStatus) bool {
	cond := meta.FindStatusCondition(st.Conditions, ConditionResolved)
	return cond != nil && cond.Status == metav1.ConditionFalse && (cond.Reason == ReasonUnauthorized || cond.Reason == ReasonNotFound)
}

func revisionNameOf(c *v1alpha1.ModelCache, commit string) string {
	hf := c.Spec.Source.HuggingFace
	return RevisionName(hf.Repo, commit, hf.Include)
}

func decide(o observed) plan {
	c := o.cache
	hf := c.Spec.Source.HuggingFace
	st := *c.Status.DeepCopy()
	st.ObservedGeneration = c.Generation
	setResolved := func(status metav1.ConditionStatus, reason, msg string) {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: ConditionResolved, Status: status, Reason: reason, Message: msg,
			ObservedGeneration: c.Generation, LastTransitionTime: metav1.NewTime(o.now),
		})
	}
	fail := func(err error) plan {
		reason, after := classify(err)
		setResolved(metav1.ConditionFalse, reason, err.Error())
		p := plan{err: err}
		if reason == ReasonRateLimited && after > 0 {
			p = plan{requeueAfter: after}
		}
		// Unauthorized and NotFound mean this namespace no longer proves access, so it loses the revision at once:
		// the webhook and the CSI driver refuse new mounts. The cache keeps its binding, and with it the files on its
		// nodes, until the origin has refused access for RecheckInterval, so one bad answer from the origin does not
		// delete the model from every node. Transient failures keep the binding for good.
		if LostAccess(&st) {
			p = plan{requeueAfter: AccessRetryInterval}
			if !o.shared {
				p.deauthorize = st.ResolvedRevision
			}
			cond := meta.FindStatusCondition(st.Conditions, ConditionResolved)
			// The grace starts at the refusal. SetStatusCondition would keep the time of an Error or RateLimited
			// before it, since the status stays False.
			if !LostAccess(&c.Status) {
				cond.LastTransitionTime = metav1.NewTime(o.now)
			}
			if !o.now.Before(cond.LastTransitionTime.Add(RecheckInterval)) {
				st.ResolvedRevision, st.TotalBytes = "", 0
			}
		}
		p.status = st
		return p
	}

	if o.res.err != nil {
		return fail(o.res.err)
	}
	m := o.res.manifest
	if m.Len() == 0 {
		return fail(fmt.Errorf("%w: no file in %s@%s matches include %q", source.ErrNotFound, hf.Repo, o.res.commit, hf.Include))
	}
	name := revisionNameOf(c, o.res.commit)
	want := &v1alpha1.ModelRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.ModelRevisionSpec{
			Source:         v1alpha1.RevisionSource{HuggingFace: &v1alpha1.HuggingFaceCommit{Repo: hf.Repo, Commit: o.res.commit}},
			Files:          revisionFiles(m),
			ManifestDigest: m.Digest().String(),
		},
	}
	var p plan
	switch {
	case o.existing == nil:
		p.create = want
	case !sameContent(o.existing.Spec, want.Spec):
		// Only a hash collision or a hand-written revision gets here. Binding to it would authorize this
		// namespace for content it never resolved.
		return fail(fmt.Errorf("ModelRevision %s exists with a different source or manifest", name))
	}
	if o.existing == nil || !slices.Contains(o.existing.Status.AuthorizedNamespaces, c.Namespace) {
		// The API server refuses a namespace past the bound, so the cache does not bind to a full revision: adding its
		// namespace would fail on every retry, and its pods could not mount the revision anyway.
		if o.existing != nil && len(o.existing.Status.AuthorizedNamespaces) >= v1alpha1.MaxAuthorizedNamespaces {
			setResolved(metav1.ConditionFalse, ReasonTooManyNamespaces, fmt.Sprintf(
				"ModelRevision %s is already authorized for %d namespaces, the most one revision allows; this cache can use it once one of them stops using it",
				name, v1alpha1.MaxAuthorizedNamespaces))
			st.ResolvedRevision, st.TotalBytes = "", 0
			return plan{status: st, requeueAfter: AccessRetryInterval}
		}
		p.authorize = name
	}
	st.ResolvedRevision, st.Commit, st.TotalBytes = name, o.res.commit, m.Size()
	setResolved(metav1.ConditionTrue, ReasonResolved, fmt.Sprintf("%s@%s, %d files", hf.Repo, o.res.commit, m.Len()))
	p.status = st
	p.requeueAfter = RecheckInterval
	return p
}

func classify(err error) (reason string, retryAfter time.Duration) {
	var retry *source.RetryableError
	switch {
	case errors.Is(err, source.ErrUnauthorized):
		return ReasonUnauthorized, 0
	case errors.Is(err, source.ErrNotFound):
		return ReasonNotFound, 0
	case errors.As(err, &retry):
		return ReasonRateLimited, retry.After
	}
	return ReasonError, 0
}

func revisionFiles(m manifest.Manifest) []v1alpha1.RevisionFile {
	files := make([]v1alpha1.RevisionFile, 0, m.Len())
	for _, f := range m.Files() {
		files = append(files, v1alpha1.RevisionFile{Path: f.Path, Size: f.Size, Digest: f.Digest.String()})
	}
	return files
}

// sameContent compares what a revision stands for. The manifest digest stands in for the file list only after
// Manifest() has checked that the files hash to it.
func sameContent(have, want v1alpha1.ModelRevisionSpec) bool {
	if have.Source.HuggingFace == nil || *have.Source.HuggingFace != *want.Source.HuggingFace {
		return false
	}
	m, err := have.Manifest()
	return err == nil && m.Digest().String() == want.ManifestDigest
}
