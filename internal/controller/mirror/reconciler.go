package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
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
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
)

// Reconciler keeps each ModelRevision's token Secret, and runs one mirror Job per revision until the revision is in
// the bucket when mirroring is on. It only does I/O; decide makes every choice.
type Reconciler struct {
	Client client.Client
	// APIReader reads Secrets by name, so the controller never caches them.
	APIReader client.Reader
	Config    Config
	Now       func() time.Time

	// swept is, by revision name, the UID of each revision whose token copy in the other mode's namespace this process
	// has deleted. Nothing writes a copy there while the process runs, so once is enough, and after a restart, which
	// a mode switch is, each revision's first pass deletes it again.
	mu    sync.Mutex
	swept map[string]types.UID
}

// Workers is how many revisions the reconciler works on at once. Each pass reads and writes only its own revision, its
// Job and its token copies. It reads the caches and their token Secrets, and never the origin, which only Jobs read.
const Workers = 4

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).Named("mirror").For(&v1alpha1.ModelRevision{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: Workers})
	if r.Config.Mirroring() {
		b = b.Owns(&batchv1.Job{})
	} else {
		// The nodes' token copy follows the caches that may lend it.
		b = b.Watches(&v1alpha1.ModelCache{}, handler.EnqueueRequestsFromMapFunc(r.revisionsOf), builder.WithPredicates(lenderChanged))
	}
	return b.Complete(r)
}

// lenderChanged passes the cache updates that can change whose token credentials picks, or the token: a new spec,
// deletion, the revision the cache resolved to, and the origin refusing it. Placement's node counts do not pass.
var lenderChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	a, b := e.ObjectOld.(*v1alpha1.ModelCache), e.ObjectNew.(*v1alpha1.ModelCache)
	return a.Generation != b.Generation || a.DeletionTimestamp.IsZero() != b.DeletionTimestamp.IsZero() ||
		a.Status.ResolvedRevision != b.Status.ResolvedRevision || modelcache.LostAccess(&a.Status) != modelcache.LostAccess(&b.Status)
}}

// revisionsOf maps a cache that names a token to every revision of its repo, any of which may read its token.
func (r *Reconciler) revisionsOf(ctx context.Context, o client.Object) []reconcile.Request {
	hf := o.(*v1alpha1.ModelCache).Spec.Source.HuggingFace
	if hf == nil || hf.TokenSecretRef == nil {
		return nil
	}
	var revs v1alpha1.ModelRevisionList
	if err := r.Client.List(ctx, &revs); err != nil {
		log.FromContext(ctx).Error(err, "list revisions", "repo", hf.Repo)
		return nil
	}
	var reqs []reconcile.Request
	for _, rev := range revs.Items {
		if src := rev.Spec.Source.HuggingFace; src != nil && src.Repo == hf.Repo {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: rev.Name}})
		}
	}
	return reqs
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var rev v1alpha1.ModelRevision
	if err := r.Client.Get(ctx, req.NamespacedName, &rev); err != nil {
		if apierrors.IsNotFound(err) {
			r.forget(req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !rev.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	o := observed{rev: &rev, now: r.Now()}
	var job batchv1.Job
	if r.Config.Mirroring() {
		switch err := r.Client.Get(ctx, types.NamespacedName{Namespace: r.Config.Namespace, Name: JobName(rev.Name)}, &job); {
		case err == nil:
			o.job = &job
		case !apierrors.IsNotFound(err):
			return ctrl.Result{}, err
		}
	}
	// With the mirror on, only a new Job reads a token.
	if !r.Config.Mirroring() || (o.job == nil && rev.Status.Mirror == nil) {
		var caches v1alpha1.ModelCacheList
		if err := r.Client.List(ctx, &caches); err != nil {
			return ctrl.Result{}, err
		}
		// The first cache whose Secret holds its token lends it. Any other read error may pass, so it is retried.
		var unusable []error
		for _, c := range credentials(&rev, caches.Items) {
			token, err := r.token(ctx, c)
			if err == nil {
				o.cred, o.token = c, token
				break
			}
			if !apierrors.IsNotFound(err) && !errors.Is(err, errNoKey) {
				return ctrl.Result{}, err
			}
			unusable = append(unusable, err)
		}
		if o.cred == nil {
			o.noToken = errors.Join(unusable...)
		}
	}

	p := decide(r.Config, o)
	logger := log.FromContext(ctx)
	if p.copyToken {
		if err := r.copyToken(ctx, &rev, o.cred, o.token); err != nil {
			return ctrl.Result{}, err
		}
	}
	if p.createJob != nil {
		if err := r.Client.Create(ctx, p.createJob); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		logger.Info("started mirror job", "job", p.createJob.Name, "withToken", p.copyToken)
	}
	if p.deleteJob {
		err := r.Client.Delete(ctx, &job, client.PropagationPolicy("Background"), client.Preconditions{UID: &job.UID})
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		logger.Info("deleted failed mirror job", "job", job.Name)
	}
	home, stale := r.Config.tokenNamespaces()
	if p.deleteToken {
		if err := r.deleteToken(ctx, home, rev.Name); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !r.sweptFor(&rev) {
		if err := r.deleteToken(ctx, stale, rev.Name); err != nil {
			return ctrl.Result{}, err
		}
		r.sweep(&rev)
	}
	if !equality.Semantic.DeepEqual(rev.Status, p.status) {
		// Only this reconciler writes mirror and conditions, so a merge patch of them cannot drop another
		// writer's change, and authorizedNamespaces is left out of the patch when it is unchanged.
		patch := client.MergeFrom(rev.DeepCopy())
		rev.Status = p.status
		if err := r.Client.Status().Patch(ctx, &rev, patch); err != nil {
			return ctrl.Result{}, err
		}
	}
	if p.err != nil {
		return ctrl.Result{}, p.err
	}
	return ctrl.Result{RequeueAfter: p.requeueAfter}, nil
}

func (r *Reconciler) sweptFor(rev *v1alpha1.ModelRevision) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.swept[rev.Name] == rev.UID
}

func (r *Reconciler) sweep(rev *v1alpha1.ModelRevision) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.swept == nil {
		r.swept = map[string]types.UID{}
	}
	r.swept[rev.Name] = rev.UID
}

func (r *Reconciler) forget(rev string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.swept, rev)
}

func (r *Reconciler) deleteToken(ctx context.Context, namespace, rev string) error {
	s := &corev1.Secret{}
	s.Name, s.Namespace = TokenSecretName(rev), namespace
	return client.IgnoreNotFound(r.Client.Delete(ctx, s))
}

// errNoKey is a cache's Secret without the key the cache names.
var errNoKey = errors.New("no such key")

// token reads the token a cache names. A missing Secret, a NotFound error, or a missing key, errNoKey, means the
// cache has no token to lend.
func (r *Reconciler) token(ctx context.Context, c *v1alpha1.ModelCache) ([]byte, error) {
	ref := c.Spec.Source.HuggingFace.TokenSecretRef
	var s corev1.Secret
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: ref.Name}, &s); err != nil {
		return nil, fmt.Errorf("read token of %s/%s: %w", c.Namespace, c.Name, err)
	}
	token, ok := s.Data[ref.Key]
	if !ok {
		return nil, fmt.Errorf("read token of %s/%s: secret %s: %w %q", c.Namespace, c.Name, ref.Name, errNoKey, ref.Key)
	}
	return token, nil
}

// copyToken makes the revision's token Secret hold the token of the cache from: it creates the Secret, or rewrites it
// when the token changed. The revision owns the copy, so deleting the revision deletes it.
func (r *Reconciler) copyToken(ctx context.Context, rev *v1alpha1.ModelRevision, from *v1alpha1.ModelCache, token []byte) error {
	ref := from.Spec.Source.HuggingFace.TokenSecretRef
	want := tokenSecret(r.Config, rev, token)
	var have corev1.Secret
	switch err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(want), &have); {
	case apierrors.IsNotFound(err):
		if err := r.Client.Create(ctx, want); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
		log.FromContext(ctx).Info("copied token", "secret", want.Name, "from", from.Namespace+"/"+ref.Name)
	case err != nil:
		return err
	case !bytes.Equal(have.Data[TokenKey], token):
		have.Data = want.Data
		if err := r.Client.Update(ctx, &have); err != nil {
			return err
		}
		log.FromContext(ctx).Info("token changed; updated its copy", "secret", want.Name, "from", from.Namespace+"/"+ref.Name)
	}
	return nil
}
