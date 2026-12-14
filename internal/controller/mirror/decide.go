// Package mirror copies each ModelRevision from its origin into the regional mirror bucket, once, through a Job.
// Only that Job talks to the origin. Node agents read the mirror.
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

// observed is everything decide reads.
type observed struct {
	rev *v1alpha1.ModelRevision
	// job is the revision's mirror Job, nil when there is none.
	job *batchv1.Job
	// cred is the cache whose token the Job reads, nil when the Job runs without one.
	cred *v1alpha1.ModelCache
	now  time.Time
}

// plan is the writes for one reconcile, applied in field order.
type plan struct {
	// copyToken copies cred's token into the Secret that createJob mounts.
	copyToken    bool
	createJob    *batchv1.Job
	deleteJob    bool
	deleteToken  bool
	status       v1alpha1.ModelRevisionStatus
	requeueAfter time.Duration
}

func decide(cfg Config, o observed) plan {
	rev := o.rev
	st := *rev.Status.DeepCopy()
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
	case o.job == nil && len(rev.Status.AuthorizedNamespaces) == 0:
		// No namespace has proved access yet, so nobody may use the bytes. The authorization write wakes this up.
	case o.job == nil:
		if wait := untilRetry(); wait > 0 {
			p.requeueAfter = wait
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

// credential picks the cache whose token the Job reads: one of the revision's repo, in a namespace authorized on
// it, with a token. A cache that already resolved to the revision proved that its token works, so those come first.
// The others matter when the revision was just authorized and its caches have not written their status yet.
func credential(rev *v1alpha1.ModelRevision, caches []v1alpha1.ModelCache) *v1alpha1.ModelCache {
	var candidates []*v1alpha1.ModelCache
	for i := range caches {
		c := &caches[i]
		hf := c.Spec.Source.HuggingFace
		if hf != nil && hf.TokenSecretRef != nil && hf.Repo == rev.Spec.Source.HuggingFace.Repo &&
			c.DeletionTimestamp.IsZero() && slices.Contains(rev.Status.AuthorizedNamespaces, c.Namespace) {
			candidates = append(candidates, c)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	return slices.MinFunc(candidates, func(a, b *v1alpha1.ModelCache) int {
		return cmp.Or(
			-cmp.Compare(boolInt(a.Status.ResolvedRevision == rev.Name), boolInt(b.Status.ResolvedRevision == rev.Name)),
			cmp.Compare(a.Namespace, b.Namespace),
			cmp.Compare(a.Name, b.Name),
		)
	})
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
