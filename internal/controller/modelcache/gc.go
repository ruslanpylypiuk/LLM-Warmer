package modelcache

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// UnreferencedSince marks a ModelRevision that no ModelCache uses, with the RFC 3339 time GC first saw it so.
const UnreferencedSince = "modelwarm.io/unreferenced-since"

// GC deletes a ModelRevision once no ModelCache has named it in status.resolvedRevision for TTL.
// A cluster-scoped revision cannot carry an ownerReference to a namespaced cache, so GC counts references itself.
type GC struct {
	Client client.Client
	TTL    time.Duration
	Now    func() time.Time
}

func (g *GC) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("modelrevision-gc").
		For(&v1alpha1.ModelRevision{}).
		// An update maps both the old and the new object, so the revision a cache moved off is swept too.
		Watches(&v1alpha1.ModelCache{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			var reqs []reconcile.Request
			for _, name := range resolvedRevisionOf(o) {
				reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
			}
			return reqs
		})).
		Complete(g)
}

type sweepAction int

const (
	keep sweepAction = iota
	mark
	unmark
	remove
)

// sweep decides one revision's fate, and how long to wait before looking again when that is all it does.
// Pods do not count: placement takes a revision off its nodes as soon as no cache uses it, so keeping the object for a
// pod that still names it would not let that pod mount it again.
func sweep(annotations map[string]string, referenced bool, now time.Time, ttl time.Duration) (sweepAction, time.Duration) {
	since, marked := annotations[UnreferencedSince]
	switch {
	case referenced && marked:
		return unmark, 0
	case referenced:
		return keep, 0
	case !marked:
		return mark, ttl
	}
	t, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return mark, ttl
	}
	if left := t.Add(ttl).Sub(now); left > 0 {
		return keep, left
	}
	return remove, 0
}

func (g *GC) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var rev v1alpha1.ModelRevision
	if err := g.Client.Get(ctx, req.NamespacedName, &rev); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !rev.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var users v1alpha1.ModelCacheList
	if err := g.Client.List(ctx, &users, client.MatchingFields{resolvedRevisionField: rev.Name}); err != nil {
		return ctrl.Result{}, err
	}
	now := g.Now()
	action, after := sweep(rev.Annotations, len(users.Items) > 0, now, g.TTL)
	var err error
	switch action {
	case mark, unmark:
		patch := client.MergeFrom(rev.DeepCopy())
		if action == mark {
			metav1.SetMetaDataAnnotation(&rev.ObjectMeta, UnreferencedSince, now.UTC().Format(time.RFC3339))
		} else {
			delete(rev.Annotations, UnreferencedSince)
		}
		err = g.Client.Patch(ctx, &rev, patch)
	case remove:
		// The preconditions refuse the delete if the revision changed since this read, for example when a
		// namespace was just authorized on it.
		err = g.Client.Delete(ctx, &rev, client.Preconditions{UID: &rev.UID, ResourceVersion: &rev.ResourceVersion})
		if apierrors.IsNotFound(err) {
			err = nil
		}
		if err == nil {
			ctrl.LoggerFrom(ctx).Info("deleted unreferenced revision", "revision", rev.Name, "unreferencedSince", rev.Annotations[UnreferencedSince])
		}
	}
	return ctrl.Result{RequeueAfter: after}, err
}
