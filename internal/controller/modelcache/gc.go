package modelcache

import (
	"context"
	"slices"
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

// GC keeps each ModelRevision's authorizedNamespaces to the namespaces in which some ModelCache holds it, and deletes
// the revision once no ModelCache has named it in status.resolvedRevision for TTL. A cluster-scoped revision cannot
// carry an ownerReference to a namespaced cache, so GC counts references itself.
type GC struct {
	Client client.Client
	// APIReader reads caches from the API server before and after GC takes a revision away from a namespace, since
	// the cache GC lists them from may lag the revision it reads.
	APIReader client.Reader
	TTL       time.Duration
	Now       func() time.Time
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
	switch revoked, err := g.revoke(ctx, &rev, users.Items); {
	case err != nil:
		return ctrl.Result{}, err
	case revoked:
		// A delete below is conditioned on the version GC just wrote.
		if err := g.APIReader.Get(ctx, req.NamespacedName, &rev); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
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

// revoke takes rev away from each namespace in which no cache holds it, so a namespace keeps a revision only while
// one of its caches uses it: not once the cache is deleted or moves to another revision. It reports whether it wrote.
//
// A cache that is binding rev keeps its namespace. The resolver writes the cache's status before it authorizes the
// namespace, so the cache holds rev before GC can see the namespace authorized for it, and GC asks the API server
// rather than trust its own cache, which may lag. One interleaving is left: the namespace was still authorized from a
// cache that just left, the binding cache found nothing to write, and GC, having asked before the binding, revokes
// after it. So GC asks again after it writes, and puts back a namespace in which a cache now holds rev.
func (g *GC) revoke(ctx context.Context, rev *v1alpha1.ModelRevision, users []v1alpha1.ModelCache) (bool, error) {
	logger := ctrl.LoggerFrom(ctx)
	var revoked []string
	for _, ns := range rev.Status.AuthorizedNamespaces {
		if slices.ContainsFunc(users, func(c v1alpha1.ModelCache) bool { return c.Namespace == ns && holds(&c, rev.Name) }) {
			continue
		}
		held, err := g.heldIn(ctx, ns, rev.Name)
		if err != nil {
			return false, err
		}
		if held {
			continue
		}
		if err := setAuthorized(ctx, g.Client, g.APIReader, rev.Name, ns, false); err != nil {
			return false, err
		}
		logger.Info("deauthorized namespace: no cache there holds the revision", "revision", rev.Name, "namespace", ns)
		revoked = append(revoked, ns)
	}
	for _, ns := range revoked {
		held, err := g.heldIn(ctx, ns, rev.Name)
		if err != nil {
			return true, err
		}
		if !held {
			continue
		}
		if err := setAuthorized(ctx, g.Client, g.APIReader, rev.Name, ns, true); err != nil {
			return true, err
		}
		logger.Info("authorized namespace again: a cache there bound the revision meanwhile", "revision", rev.Name, "namespace", ns)
	}
	return len(revoked) > 0, nil
}

// heldIn asks the API server whether some cache in ns holds the revision called rev.
func (g *GC) heldIn(ctx context.Context, ns, rev string) (bool, error) {
	var caches v1alpha1.ModelCacheList
	if err := g.APIReader.List(ctx, &caches, client.InNamespace(ns)); err != nil {
		return false, err
	}
	return slices.ContainsFunc(caches.Items, func(c v1alpha1.ModelCache) bool { return holds(&c, rev) }), nil
}
