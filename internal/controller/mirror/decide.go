// Package mirror gives each ModelRevision what nodes need to fetch it. When the controller mirrors, a Job copies the
// revision from its origin into the regional mirror bucket once, and nodes read the mirror. Otherwise nodes read the
// origin, and the revision's status.origin names the token Secret they send. A gated repo's token is copied from a
// ModelCache in an authorized namespace into that Secret, in the controller's namespace for the Job, or in the node
// namespace for the nodes.
package mirror

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
)

const (
	ConditionMirrored = "Mirrored"

	ReasonMirroring = "Mirroring"
	ReasonMirrored  = "Mirrored"
	ReasonFailed    = "Failed"
)

// RetryInterval is how long a revision waits after a failed Job before the next one. The failed Job, and its pod
// logs, are kept that long.
const RetryInterval = 10 * time.Minute

// TokenResyncInterval is how often the nodes' token copy is checked against its source Secret. Nothing watches
// Secrets, since that needs list on every Secret in the cluster, so a rotated token reaches the nodes within this.
const TokenResyncInterval = 10 * time.Minute

// observed is everything decide reads.
type observed struct {
	rev *v1alpha1.ModelRevision
	// job is the revision's mirror Job, nil when there is none.
	job *batchv1.Job
	// cred is the cache whose token the Job or the nodes read, and token is that token. cred is nil when no
	// authorized cache has a token to lend.
	cred  *v1alpha1.ModelCache
	token []byte
	// noToken says why each authorized cache that names a token cannot lend it, when none can. It is nil when one
	// can, or when none names a token.
	noToken error
	now     time.Time
}

// plan is the writes for one reconcile, applied in field order.
type plan struct {
	// copyToken makes the revision's token Secret hold cred's token: it creates the Secret, or rewrites it when the
	// token changed.
	copyToken   bool
	createJob   *batchv1.Job
	deleteJob   bool
	deleteToken bool
	status      v1alpha1.ModelRevisionStatus
	// err, when set, is returned once the plan is applied, so the reconciler backs off through the workqueue's rate
	// limiter. Otherwise it requeues after requeueAfter.
	err          error
	requeueAfter time.Duration
}

func decide(cfg Config, o observed) plan {
	if !cfg.Mirroring() {
		return decideOrigin(o)
	}
	rev := o.rev
	st := *rev.Status.DeepCopy()
	// status.origin is for nodes that read the origin, which they do not while the controller mirrors.
	st.Origin = nil
	set := func(status metav1.ConditionStatus, reason, msg string) {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: ConditionMirrored, Status: status, Reason: reason, Message: msg,
			ObservedGeneration: rev.Generation, LastTransitionTime: metav1.NewTime(o.now),
		})
	}
	cond := meta.FindStatusCondition(rev.Status.Conditions, ConditionMirrored)
	// untilRetry is how long a failed attempt still has to wait, zero when there is no failure to wait out.
	untilRetry := func() time.Duration {
		if cond == nil || cond.Status != metav1.ConditionFalse {
			return 0
		}
		return max(cond.LastTransitionTime.Add(RetryInterval).Sub(o.now), 0)
	}
	running := fmt.Sprintf("job %s/%s copies %s@%s to %s", cfg.Namespace, JobName(rev.Name),
		rev.Spec.Source.HuggingFace.Repo, rev.Spec.Source.HuggingFace.Commit, cfg.Location.URI())

	var p plan
	switch failed := jobCondition(o.job, batchv1.JobFailed); {
	case rev.Status.Mirror != nil:
		// A copy kept for nodes before mirroring was turned on.
		p.deleteToken = holdsToken(rev)
	case o.job == nil && len(rev.Status.AuthorizedNamespaces) == 0:
		// No namespace has proved access yet, so nobody may use the bytes. The authorization write wakes this up.
	case o.job == nil:
		if wait := untilRetry(); wait > 0 {
			p.requeueAfter = wait
			break
		}
		if o.noToken != nil {
			// A Job without the token a cache names would fail on a gated repo.
			p.err = o.noToken
			break
		}
		p.copyToken = o.cred != nil
		p.createJob = jobFor(cfg, rev, o.cred != nil)
		set(metav1.ConditionUnknown, ReasonMirroring, running)
	case jobCondition(o.job, batchv1.JobComplete) != nil:
		verifiedAt := metav1.NewTime(o.now)
		if t := o.job.Status.CompletionTime; t != nil {
			verifiedAt = *t
		}
		st.Mirror = &v1alpha1.Mirror{URI: cfg.Location.URI(), VerifiedAt: &verifiedAt}
		set(metav1.ConditionTrue, ReasonMirrored, fmt.Sprintf("%d files verified in %s", len(rev.Spec.Files), cfg.Location.URI()))
		p.deleteToken = true
	case failed != nil && (cond == nil || cond.Status != metav1.ConditionFalse):
		set(metav1.ConditionFalse, ReasonFailed, fmt.Sprintf("job %s/%s failed (%s): %s; its pod logs are kept for %v",
			cfg.Namespace, o.job.Name, failed.Reason, failed.Message, RetryInterval))
		p.deleteToken = true
		p.requeueAfter = RetryInterval
	case failed != nil:
		if p.requeueAfter = untilRetry(); p.requeueAfter == 0 {
			// The next reconcile, on the Job's deletion, starts a new one.
			p.deleteJob = true
		}
	default:
		set(metav1.ConditionUnknown, ReasonMirroring, running)
	}
	p.status = st
	return p
}

// decideOrigin prepares a revision for nodes that read its origin. Once some namespace is authorized, status.origin
// names the token Secret the nodes send, or none when no authorized cache names a token. Placement waits for it,
// so a node is never told to fetch a gated revision before its token is in place.
func decideOrigin(o observed) plan {
	rev := o.rev
	st := *rev.Status.DeepCopy()
	var p plan
	switch {
	case o.cred != nil:
		p.copyToken = true
		st.Origin = &v1alpha1.Origin{CredentialsSecret: TokenSecretName(rev.Name)}
		p.requeueAfter = TokenResyncInterval
	case len(rev.Status.AuthorizedNamespaces) == 0:
		// No namespace has proved access yet, so nobody may use the bytes. The authorization write wakes this up.
		st.Origin = nil
		p.deleteToken = holdsToken(rev)
	case o.noToken != nil:
		// Caches name a token, but none can be read: the repo may be gated, so placement waits for one.
		st.Origin = nil
		p.deleteToken = holdsToken(rev)
		p.err = o.noToken
	default:
		st.Origin = &v1alpha1.Origin{}
		p.deleteToken = holdsToken(rev)
	}
	p.status = st
	return p
}

// holdsToken reports whether the revision's status names its token Secret, which then exists.
func holdsToken(rev *v1alpha1.ModelRevision) bool {
	return rev.Status.Origin != nil && rev.Status.Origin.CredentialsSecret != ""
}

func jobCondition(job *batchv1.Job, t batchv1.JobConditionType) *batchv1.JobCondition {
	if job == nil {
		return nil
	}
	for i, c := range job.Status.Conditions {
		if c.Type == t && c.Status == corev1.ConditionTrue {
			return &job.Status.Conditions[i]
		}
	}
	return nil
}

// credentials returns, best first, the caches whose token the Job or the nodes may read: those of the revision's repo,
// in a namespace authorized on it, with a token the origin did not refuse last time. The reconciler takes the first
// whose Secret holds its token. A cache that already resolved to the revision proved that its token works, so those
// come first. The others matter when the revision was just authorized and its caches have not written their status yet.
func credentials(rev *v1alpha1.ModelRevision, caches []v1alpha1.ModelCache) []*v1alpha1.ModelCache {
	var candidates []*v1alpha1.ModelCache
	for i := range caches {
		c := &caches[i]
		hf := c.Spec.Source.HuggingFace
		if hf != nil && hf.TokenSecretRef != nil && hf.Repo == rev.Spec.Source.HuggingFace.Repo && !modelcache.LostAccess(&c.Status) &&
			c.DeletionTimestamp.IsZero() && slices.Contains(rev.Status.AuthorizedNamespaces, c.Namespace) {
			candidates = append(candidates, c)
		}
	}
	slices.SortFunc(candidates, func(a, b *v1alpha1.ModelCache) int {
		return cmp.Or(
			-cmp.Compare(boolInt(a.Status.ResolvedRevision == rev.Name), boolInt(b.Status.ResolvedRevision == rev.Name)),
			cmp.Compare(a.Namespace, b.Namespace),
			cmp.Compare(a.Name, b.Name),
		)
	})
	return candidates
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
