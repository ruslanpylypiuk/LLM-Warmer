package nodecache

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	ctrlsource "sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/compile"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/warm"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

// mirrorProbeTimeout bounds the one-off mirror read, which runs inside a reconcile.
const mirrorProbeTimeout = time.Minute

type Config struct {
	NodeName string
	// Workers bounds the node's concurrent reads from the mirror or the origin, across all revisions.
	Workers int
	// ProbeDisk measures the store disk's read throughput. It runs in the background, and no fetch starts meanwhile,
	// unless the NodeCache status has a disk number already and DiskProbed is set. Nil never measures.
	ProbeDisk func() (int64, error)
	// DiskProbed says the store's filesystem was measured before, so a disk number in the status is its own.
	DiskProbed bool
	// InUse counts the pods that mount each revision. Nil means none do. A revision a pod mounts is never removed.
	InUse func() (map[manifest.RevisionName]int32, error)
	// Namespace holds the credentials Secrets that NodeCache.spec names: the node namespace, where the controller copies them.
	Namespace string
	// HF reads revisions from Hugging Face. Its Token is set for each fetch, from the revision's credentials Secret.
	HF hf.Client
	// GPU reads the node's GPUs for status.gpu, on every pass. It returns nil and no error on a node without an NVIDIA
	// driver, and only values status.gpu's bounds admit. Nil reports no GPU.
	GPU func() (*v1alpha1.NodeGPU, error)
	// Trees are the node's compile cache trees. The agent deletes every one that no entry or request names. Nil keeps
	// none and deletes none.
	Trees *compile.Store
	// Capture answers a compile cache capture request, with the node's class. Nil fails every request.
	Capture func(v1alpha1.NodeCapture, compilekey.NodeClass) v1alpha1.NodeCaptureStatus
	// Pulls pulls the spec's images. Nil fails every image.
	Pulls Pulls
	// PullDeadline is how long a pull reader may wait for its container to start before its image is Failed and
	// pulled again after a backoff.
	PullDeadline time.Duration
	// Events records the end of each pull on the NodeCache. Nil records none.
	Events events.EventRecorder
}

var errInUse = errors.New("a pod mounts the revision")

// Reconciler drives one node's store towards its NodeCache spec. It only does I/O; decide makes every choice.
// Reconcile never runs concurrently with itself, so it owns the fields below the fetcher without a lock.
type Reconciler struct {
	client client.Client
	// api reads from the API server by name what the agent must not cache: credentials Secrets, which it may not
	// list, and the ModelRevisions its NodeCache names, of which a cache would hold every one in the cluster.
	api     client.Reader
	store   *store.Store
	mirror  func(s3.Location) (source.Source, error)
	cfg     Config
	now     func() time.Time
	events  chan event.GenericEvent
	fetcher *fetcher

	// revisions are the ModelRevisions the spec names, as read last.
	revisions    map[string]*v1alpha1.ModelRevision
	io           *v1alpha1.NodeIO
	mirrorProbed bool
	lastWrite    time.Time
	// diskChecked is set once a reconcile decided whether to measure the disk.
	diskChecked bool
	// diskProbe receives the disk probe's result, zero if it failed. It is nil when no probe runs.
	diskProbe chan int64
	// gpuRead is what the last GPU read gave, as logged.
	gpuRead string
	// pullFailures are each image's last failed pull, as the last written status has them.
	pullFailures map[v1alpha1.ImageRef]pullFailure
	// written is the images of the last status this agent wrote, nil before its first write.
	written *writtenImages
}

// writtenImages are the images of a status write, and the NodeCache it went to. The cache may not show the write yet
// at the next pass: the delete of a pull reader, which follows the write, wakes that pass.
type writtenImages struct {
	uid    types.UID
	images []v1alpha1.NodeImageStatus
}

// New returns a Reconciler whose fetches run until ctx ends. mirror builds the source for a mirror location, and api
// reads ModelRevisions and the credentials Secrets for the origin.
func New(ctx context.Context, c client.Client, api client.Reader, st *store.Store, mirror func(s3.Location) (source.Source, error), cfg Config, now func() time.Time) *Reconciler {
	r := &Reconciler{client: c, api: api, store: st, mirror: mirror, cfg: cfg, now: now, events: make(chan event.GenericEvent, 1)}
	r.fetcher = newFetcher(ctx, st, r.open, cfg.Workers, r.Wake, now, ctrl.Log.WithName("fetch"))
	return r
}

// Wake queues a reconcile. A full channel already holds one, which reads the latest state when it runs.
func (r *Reconciler) Wake() {
	select {
	case r.events <- event.GenericEvent{Object: &v1alpha1.NodeCache{}}:
	default:
	}
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	self := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: r.cfg.NodeName}}}
	})
	b := ctrl.NewControllerManagedBy(mgr).
		Named("nodecache").
		// The agent's own status writes change no generation, so they wake nothing.
		For(&v1alpha1.NodeCache{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(ctrlsource.Channel(r.events, self))
	if r.cfg.Pulls != nil {
		b = b.Watches(&corev1.Pod{}, self, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			_, ok := o.GetLabels()[warm.LabelImage]
			return ok
		})))
	}
	return b.Complete(r)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != r.cfg.NodeName {
		return ctrl.Result{}, nil
	}
	var nc v1alpha1.NodeCache
	if err := r.client.Get(ctx, req.NamespacedName, &nc); err != nil {
		// No NodeCache yet: the disk is left alone rather than read as an empty spec.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	r.checkDisk(ctx, nc.Status.IO)
	revs, err := r.readRevisions(ctx, nc.Spec.Revisions)
	if err != nil {
		return ctrl.Result{}, err
	}
	prev := nc.Status
	if w := r.written; w != nil && w.uid == nc.UID {
		prev.Images = w.images
	}
	// Fetches are read before the disk, so a fetch seen as ended has its result on disk.
	o := observed{spec: nc.Spec.Revisions, prev: prev, fetches: r.fetcher.snapshot(),
		revisions: revs, resident: map[manifest.RevisionName]int64{}}
	if r.cfg.InUse != nil {
		if o.inUse, err = r.cfg.InUse(); err != nil {
			return ctrl.Result{}, err
		}
	}
	if o.disk, err = r.store.Scan(); err != nil {
		return ctrl.Result{}, err
	}
	// Read before the free space, so a file that starts between the two reads is counted twice rather than never.
	o.unallocated = make(map[string]int64, len(revs))
	for name, rev := range revs {
		m, err := rev.Spec.Manifest()
		if err != nil {
			continue
		}
		if o.unallocated[name], err = r.store.Unallocated(m); err != nil {
			return ctrl.Result{}, err
		}
	}
	u, err := r.store.Usage()
	if err != nil {
		return ctrl.Result{}, err
	}
	o.capacity, o.free, o.floor = u.Capacity, u.Free, u.Floor
	if o.reserved, err = r.store.Reserved(); err != nil {
		return ctrl.Result{}, err
	}
	for _, d := range o.disk {
		if !d.Complete() {
			continue
		}
		// A fetch that replaces the revision may have removed its marker since the scan.
		switch n, _, err := r.store.Resident(d.Name); {
		case err == nil:
			o.resident[d.Name] = n
		case !errors.Is(err, store.ErrNotReady):
			return ctrl.Result{}, err
		}
	}
	o.gpu, o.gpuFailed = r.readGPU(ctx)
	o.captures, o.entries = nc.Spec.Captures, nc.Spec.CompileCaches
	if o.trees, err = r.scanTrees(); err != nil {
		return ctrl.Result{}, err
	}
	o.io, o.mirrorProbed, o.lastWrite, o.now = r.io, r.mirrorProbed, r.lastWrite, r.now()
	o.diskProbing = r.diskProbe != nil
	o.images, o.pulling, o.pullDeadline, o.pullFailures = nc.Spec.Images, r.cfg.Pulls != nil, r.cfg.PullDeadline, r.pullFailures
	if r.cfg.Pulls != nil {
		if o.pulls, err = r.cfg.Pulls.List(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}

	p := decide(o)
	if p.probe != nil {
		r.probeMirror(ctx, *p.probe)
		o.io, o.mirrorProbed, o.now = r.io, r.mirrorProbed, r.now()
		p = decide(o)
	}
	if len(p.capture) > 0 {
		o.answers = r.capture(ctx, p.capture, compilekey.NodeClassOf(o.gpu))
		if o.trees, err = r.scanTrees(); err != nil {
			return ctrl.Result{}, err
		}
		o.now = r.now()
		p = decide(o)
	}
	if len(p.startPulls) > 0 {
		o.started = r.startPulls(ctx, p.startPulls)
		p = decide(o)
	}

	logger := log.FromContext(ctx)
	for _, name := range p.cancel {
		r.fetcher.cancel(name)
	}
	var errs []error
	for _, name := range p.remove {
		// decide saw no mount, but a publish may have come since; the guard checks again under the revision's lock,
		// which publishing holds too.
		switch err := r.store.Remove(name, func() error { return r.unused(name) }); {
		case errors.Is(err, errInUse):
			logger.Info("kept revision a pod mounts", "revision", name.String())
		case err != nil:
			errs = append(errs, err)
		default:
			logger.Info("removed revision", "revision", name.String())
		}
	}
	if p.keep != nil {
		n, err := r.store.DropPartials(func(d manifest.Digest) bool { return p.keep[d] })
		errs = append(errs, err)
		if n > 0 {
			logger.Info("dropped partial downloads no wanted revision needs", "blobs", n)
		}
	}
	if r.cfg.Trees != nil {
		removed, err := r.cfg.Trees.Prune(func(name string) bool { return p.keepTrees[name] })
		errs = append(errs, err)
		for _, name := range removed {
			logger.Info("removed compile cache tree", "tree", name)
		}
	}
	for _, j := range p.start {
		r.fetcher.start(j)
		logger.Info("fetch started", "revision", j.name.String(), "from", j.from(), "bytes", j.manifest.Size())
	}
	written := !p.writeStatus
	if p.writeStatus {
		patch := client.MergeFrom(nc.DeepCopy())
		nc.Status = p.status
		// The agent is the only writer of this status, so a merge patch without a resourceVersion loses nothing.
		if err := r.client.Status().Patch(ctx, &nc, patch); err != nil {
			errs = append(errs, err)
		} else {
			r.lastWrite, written = o.now, true
			r.written = &writtenImages{uid: nc.UID, images: p.status.Images}
		}
	}
	// A pull that ended is reported, and its reader deleted, only once the status says so: otherwise the next pass
	// sees the reader again.
	if written {
		errs = append(errs, r.finishPulls(ctx, &nc, p))
	}
	return ctrl.Result{RequeueAfter: p.requeueAfter}, errors.Join(errs...)
}

// open returns where j reads: the mirror, or the origin with the token in j's credentials Secret. The Secret is read
// at every fetch, so a rotated token takes effect at the next one.
func (r *Reconciler) open(ctx context.Context, j job) (source.Source, error) {
	if j.mirror != nil {
		return r.mirror(*j.mirror)
	}
	hc := r.cfg.HF
	if name := j.origin.credentials; name != "" {
		var s corev1.Secret
		if err := r.api.Get(ctx, types.NamespacedName{Namespace: r.cfg.Namespace, Name: name}, &s); err != nil {
			return nil, fmt.Errorf("read credentials: %w", err)
		}
		token, ok := s.Data[v1alpha1.CredentialsKey]
		if !ok {
			return nil, fmt.Errorf("read credentials: secret %s/%s has no key %q", r.cfg.Namespace, name, v1alpha1.CredentialsKey)
		}
		hc.Token = strings.TrimSpace(string(token))
	}
	return hc.Source(j.origin.repo, j.origin.commit), nil
}

// readRevisions returns the ModelRevisions that spec names and that exist, by name. It reads one only until it has
// what its entry needs: a ModelRevision's spec never changes, nor does its mirror once set, and decide reads nothing
// else of it. Nothing wakes the agent when a ModelRevision changes, so one still waiting is read again on the next
// pass, within idleInterval.
func (r *Reconciler) readRevisions(ctx context.Context, spec []v1alpha1.NodeRevision) (map[string]*v1alpha1.ModelRevision, error) {
	revs := make(map[string]*v1alpha1.ModelRevision, len(spec))
	for _, want := range spec {
		rev := r.revisions[want.Name]
		if rev == nil || want.Source == v1alpha1.SourceMirror && rev.Status.Mirror == nil {
			rev = &v1alpha1.ModelRevision{}
			switch err := r.api.Get(ctx, client.ObjectKey{Name: want.Name}, rev); {
			case apierrors.IsNotFound(err):
				continue
			case err != nil:
				return nil, err
			}
		}
		revs[want.Name] = rev
	}
	r.revisions = revs
	return revs, nil
}

func (r *Reconciler) scanTrees() ([]compile.Tree, error) {
	if r.cfg.Trees == nil {
		return nil, nil
	}
	return r.cfg.Trees.Scan()
}

// capture answers each request, one after another, with the node's class.
func (r *Reconciler) capture(ctx context.Context, reqs []v1alpha1.NodeCapture, node compilekey.NodeClass) map[types.UID]v1alpha1.NodeCaptureStatus {
	out := make(map[types.UID]v1alpha1.NodeCaptureStatus, len(reqs))
	for _, c := range reqs {
		start := time.Now()
		a := v1alpha1.NodeCaptureStatus{PodUID: c.PodUID, Phase: v1alpha1.CaptureFailed, Message: "this agent does not capture compile caches"}
		if r.cfg.Capture != nil {
			a = r.cfg.Capture(c, node)
		}
		out[c.PodUID] = a
		log.FromContext(ctx).Info("answered compile cache capture request", "pod", c.Namespace+"/"+string(c.PodUID),
			"phase", a.Phase, "tree", a.Name, "seed", a.Seed, "files", a.Files, "newFiles", a.NewFiles, "message", a.Message,
			"seconds", time.Since(start).Seconds())
	}
	return out
}

// readGPU returns the node's GPUs, or nil when it has none or they did not read, and whether the read failed. A read
// that fails leaves status.gpu out and fails nothing else, as status.gpu only keys compile caches. It logs only when
// what it reads changes, since it reads on every pass, so a driver reloaded under a running agent shows within
// idleInterval.
func (r *Reconciler) readGPU(ctx context.Context) (gpu *v1alpha1.NodeGPU, failed bool) {
	if r.cfg.GPU == nil {
		return nil, false
	}
	gpu, err := r.cfg.GPU()
	read := fmt.Sprintf("%v", err)
	if gpu != nil {
		read = fmt.Sprintf("%q %s", gpu.Models, gpu.DriverMajor)
	}
	if read != r.gpuRead {
		r.gpuRead = read
		logger := log.FromContext(ctx)
		switch {
		case err != nil:
			logger.Error(err, "cannot read the node's GPUs; status.gpu is left out")
		case gpu == nil:
			logger.Info("no NVIDIA driver; status.gpu is left out")
		default:
			logger.Info("read the node's GPUs", "models", gpu.Models, "driverMajor", gpu.DriverMajor)
		}
	}
	if err != nil {
		return nil, true
	}
	return gpu, false
}

func (r *Reconciler) unused(name manifest.RevisionName) error {
	if r.cfg.InUse == nil {
		return nil
	}
	inUse, err := r.cfg.InUse()
	if err != nil {
		return err
	}
	if inUse[name] > 0 {
		return errInUse
	}
	return nil
}

// checkDisk, at the first reconcile, keeps the disk number in the status if this store's filesystem is the one it was
// measured on, and otherwise starts the disk probe in the background. It takes the probe's result once it ends.
func (r *Reconciler) checkDisk(ctx context.Context, prev *v1alpha1.NodeIO) {
	if !r.diskChecked {
		r.diskChecked = true
		if prev != nil {
			r.io = prev.DeepCopy()
			if !r.cfg.DiskProbed {
				r.io.DiskReadBps = 0
				if r.io.MirrorReadBps == 0 {
					r.io = nil
				}
			}
		}
		if r.cfg.ProbeDisk != nil && (r.io == nil || r.io.DiskReadBps == 0) {
			done := make(chan int64, 1)
			r.diskProbe = done
			logger := log.FromContext(ctx)
			go func() {
				start := time.Now()
				bps, err := r.cfg.ProbeDisk()
				if err != nil {
					logger.Error(err, "disk probe failed")
				} else {
					logger.Info("measured disk read throughput", "bytesPerSecond", bps, "seconds", time.Since(start).Seconds())
				}
				done <- bps
				r.Wake()
			}()
		}
	}
	if r.diskProbe == nil {
		return
	}
	select {
	case bps := <-r.diskProbe:
		r.diskProbe = nil
		if bps > 0 {
			at := metav1.NewTime(r.now()).Rfc3339Copy()
			io := &v1alpha1.NodeIO{DiskReadBps: bps, MeasuredAt: &at}
			if r.io != nil {
				io.MirrorReadBps = r.io.MirrorReadBps
			}
			r.io = io
		}
	default:
	}
}

// probeMirror measures mirror throughput once. A failure is logged and not retried: the fetch from the same mirror
// reports its own error.
func (r *Reconciler) probeMirror(ctx context.Context, b mirrorBlob) {
	ctx, cancel := context.WithTimeout(ctx, mirrorProbeTimeout)
	defer cancel()
	logger := log.FromContext(ctx).WithValues("mirror", b.mirror.URI(), "file", b.file.Path)
	r.mirrorProbed = true
	src, err := r.mirror(b.mirror)
	var bps int64
	if err == nil {
		bps, err = probeMirror(ctx, src, b.file, r.cfg.Workers)
	}
	if err != nil {
		logger.Error(err, "mirror probe failed")
		return
	}
	at := metav1.NewTime(r.now()).Rfc3339Copy()
	io := &v1alpha1.NodeIO{MirrorReadBps: bps, MeasuredAt: &at}
	if r.io != nil {
		io.DiskReadBps = r.io.DiskReadBps
	}
	r.io = io
	logger.Info("measured mirror read throughput", "bytesPerSecond", bps, "bytes", min(b.file.Size, mirrorProbeBytes))
}
