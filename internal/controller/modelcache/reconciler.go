package modelcache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
)

const resolvedRevisionField = "status.resolvedRevision"

// IndexResolvedRevision lets both controllers list the caches that use one revision.
func IndexResolvedRevision(ctx context.Context, idx client.FieldIndexer) error {
	return idx.IndexField(ctx, &v1alpha1.ModelCache{}, resolvedRevisionField, resolvedRevisionOf)
}

func resolvedRevisionOf(o client.Object) []string {
	if name := o.(*v1alpha1.ModelCache).Status.ResolvedRevision; name != "" {
		return []string{name}
	}
	return nil
}

// FieldManager owns, through server-side apply, the ModelCache status fields this reconciler writes:
// observedGeneration, resolvedRevision, commit, totalBytes and the Resolved condition. Placement applies nodes and
// the Ready condition under its own manager.
const FieldManager = "modelwarm-modelcache"

// Reconciler resolves each ModelCache with its own token and binds it to a shared ModelRevision. It only does
// I/O; decide makes every choice.
type Reconciler struct {
	Client client.Client
	// APIReader reads Secrets, so the controller never lists or watches them, and the revisions it is about to
	// write, so it never acts on a stale copy.
	APIReader client.Reader
	// HF holds the endpoint and HTTP client. Token is set per cache.
	HF  hf.Client
	Now func() time.Time

	// holds is, by token, when the delay the origin last asked for ends; the empty token is every cache without one. The
	// origin limits each token apart. Until then no resolve with that token asks it anything, so the Workers that run at
	// once send no more requests into a rate limit than one would, and no namespace waits for another's token.
	mu    sync.Mutex
	holds map[string]time.Time
}

// Workers is how many caches resolve at once. Each resolve reads its own cache and token, and writes its own cache's
// status. Caches that share a revision create it once, the second create finding it there, and authorize their
// namespaces by patches with an optimistic lock that retry on a conflict. GC puts right a namespace two caches left
// authorized as each saw the other hold the revision.
const Workers = 4

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	onlyDeletes := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("modelcache").
		// Status writes do not bump the generation, so the controller's own writes do not trigger a resolve.
		For(&v1alpha1.ModelCache{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// A revision deleted while a cache still names it, such as by GC racing a new binding, is recreated now
		// rather than at the next recheck.
		Watches(&v1alpha1.ModelRevision{}, handler.EnqueueRequestsFromMapFunc(r.cachesUsing), builder.WithPredicates(onlyDeletes)).
		WithOptions(controller.Options{MaxConcurrentReconciles: Workers}).
		Complete(r)
}

func (r *Reconciler) cachesUsing(ctx context.Context, rev client.Object) []reconcile.Request {
	var caches v1alpha1.ModelCacheList
	if err := r.Client.List(ctx, &caches, client.MatchingFields{resolvedRevisionField: rev.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "list caches using revision", "revision", rev.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(caches.Items))
	for _, c := range caches.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&c)})
	}
	return reqs
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var c v1alpha1.ModelCache
	if err := r.Client.Get(ctx, req.NamespacedName, &c); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !c.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	o := observed{cache: &c, res: r.resolve(ctx, &c), now: r.Now()}
	if o.res.err == nil && o.res.manifest.Len() > 0 {
		var rev v1alpha1.ModelRevision
		switch err := r.APIReader.Get(ctx, types.NamespacedName{Name: revisionNameOf(&c, o.res.commit)}, &rev); {
		case err == nil:
			o.existing = &rev
		case !apierrors.IsNotFound(err):
			return ctrl.Result{}, err
		}
	}
	if old := c.Status.ResolvedRevision; old != "" {
		var same v1alpha1.ModelCacheList
		if err := r.Client.List(ctx, &same, client.InNamespace(c.Namespace), client.MatchingFields{resolvedRevisionField: old}); err != nil {
			return ctrl.Result{}, err
		}
		o.shared = slices.ContainsFunc(same.Items, func(other v1alpha1.ModelCache) bool { return other.Name != c.Name && holds(&other, old) })
	}

	p := decide(o)
	logger := log.FromContext(ctx)
	if p.create != nil {
		if err := r.Client.Create(ctx, p.create); err != nil && !apierrors.IsAlreadyExists(err) {
			// The cache cannot bind to a revision the API server refused, as one with too many files: its status says
			// why, as for a failed resolve.
			o.res = resolution{err: fmt.Errorf("create ModelRevision %s: %w", p.create.Name, err)}
			p = decide(o)
		} else {
			logger.Info("created revision", "revision", p.create.Name, "commit", o.res.commit)
		}
	}
	if p.deauthorize != "" {
		if err := setAuthorized(ctx, r.Client, r.APIReader, p.deauthorize, c.Namespace, false); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("deauthorized namespace", "revision", p.deauthorize, "reason", p.err)
	}
	if !equality.Semantic.DeepEqual(c.Status, p.status) {
		ac, err := statusApply(&c, p.status)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Client.Status().Apply(ctx, ac, client.FieldOwner(FieldManager), client.ForceOwnership); err != nil {
			return ctrl.Result{}, err
		}
	}
	if p.authorize != "" {
		if err := setAuthorized(ctx, r.Client, r.APIReader, p.authorize, c.Namespace, true); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("authorized namespace", "revision", p.authorize)
	}
	if p.err != nil {
		return ctrl.Result{}, p.err
	}
	return ctrl.Result{RequeueAfter: p.requeueAfter}, nil
}

// statusApply carries only the status fields this reconciler owns. A field left out because it is empty is
// removed, since this manager is its only writer.
func statusApply(c *v1alpha1.ModelCache, st v1alpha1.ModelCacheStatus) (runtime.ApplyConfiguration, error) {
	status := map[string]any{"observedGeneration": st.ObservedGeneration}
	if st.ResolvedRevision != "" {
		status["resolvedRevision"] = st.ResolvedRevision
	}
	if st.Commit != "" {
		status["commit"] = st.Commit
	}
	if st.TotalBytes != 0 {
		status["totalBytes"] = st.TotalBytes
	}
	if cond := meta.FindStatusCondition(st.Conditions, ConditionResolved); cond != nil {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cond)
		if err != nil {
			return nil, err
		}
		status["conditions"] = []any{u}
	}
	u := &unstructured.Unstructured{Object: map[string]any{"status": status}}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("ModelCache")
	u.SetNamespace(c.Namespace)
	u.SetName(c.Name)
	return client.ApplyConfigurationFromUnstructured(u), nil
}

func (r *Reconciler) resolve(ctx context.Context, c *v1alpha1.ModelCache) resolution {
	token, err := r.token(ctx, c)
	if err != nil {
		return resolution{err: err}
	}
	if wait := r.held(token); wait > 0 {
		return resolution{err: &source.RetryableError{Err: errors.New("hf: not asked yet: the origin asked the last resolve with this token to wait"), After: wait}}
	}
	hc := r.HF
	hc.Token = token
	src := c.Spec.Source.HuggingFace
	commit, m, err := hc.Resolve(ctx, src.Repo, ref(c), src.Include)
	var retry *source.RetryableError
	if errors.As(err, &retry) && retry.After > 0 {
		r.holdFor(token, retry.After)
	}
	return resolution{commit: commit, manifest: m, err: err}
}

// held is how long the delay the origin last asked of token still runs.
func (r *Reconciler) held(token string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holds[token].Sub(r.Now())
}

func (r *Reconciler) holdFor(token string, d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.Now()
	maps.DeleteFunc(r.holds, func(_ string, until time.Time) bool { return !until.After(now) })
	if r.holds == nil {
		r.holds = map[string]time.Time{}
	}
	if until := now.Add(d); until.After(r.holds[token]) {
		r.holds[token] = until
	}
}

// token reads the cache's own Secret. A missing Secret or key leaves the namespace unable to prove access, so it
// counts as unauthorized.
func (r *Reconciler) token(ctx context.Context, c *v1alpha1.ModelCache) (string, error) {
	ref := c.Spec.Source.HuggingFace.TokenSecretRef
	if ref == nil {
		return "", nil
	}
	var s corev1.Secret
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: ref.Name}, &s); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("%w: secret %s/%s not found", source.ErrUnauthorized, c.Namespace, ref.Name)
		}
		return "", err
	}
	b, ok := s.Data[ref.Key]
	if !ok {
		return "", fmt.Errorf("%w: secret %s/%s has no key %q", source.ErrUnauthorized, c.Namespace, ref.Name, ref.Key)
	}
	return strings.TrimSpace(string(b)), nil
}

// setAuthorized adds ns to or removes it from a revision's authorizedNamespaces. It re-reads the revision on
// every attempt and patches with an optimistic lock, so concurrent writers never drop each other's namespaces.
func setAuthorized(ctx context.Context, c client.Client, reader client.Reader, name, ns string, authorized bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var rev v1alpha1.ModelRevision
		if err := reader.Get(ctx, types.NamespacedName{Name: name}, &rev); err != nil {
			if !authorized && apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if slices.Contains(rev.Status.AuthorizedNamespaces, ns) == authorized {
			return nil
		}
		patch := client.MergeFromWithOptions(rev.DeepCopy(), client.MergeFromWithOptimisticLock{})
		if authorized {
			rev.Status.AuthorizedNamespaces = append(rev.Status.AuthorizedNamespaces, ns)
			slices.Sort(rev.Status.AuthorizedNamespaces)
		} else {
			rev.Status.AuthorizedNamespaces = slices.DeleteFunc(rev.Status.AuthorizedNamespaces, func(s string) bool { return s == ns })
		}
		return c.Status().Patch(ctx, &rev, patch)
	})
}
