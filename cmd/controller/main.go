// Command controller is the ModelWarm control plane: revision resolution, origin tokens and the optional regional
// mirror, placement, node labels, pod webhook, cold-start reports. "controller mirror" is the body of a mirror Job.
package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/apiwarn"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/compile"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/mirror"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/placement"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/webhook"
)

var version = "dev"

const (
	inClusterNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	cacheSyncWait          = 200 * time.Millisecond
)

type options struct {
	healthAddr, metricsAddr    string
	namespace, nodeNamespace   string
	hfEndpoint                 string
	revisionTTL                time.Duration
	mirrorBucket, mirrorPrefix string
	mirrorImage, mirrorSA      string
	mirrorNodeSelector         string
	mirrorTolerations          string
	webhookName                string
	coldstartReadLogs          bool
	compileCache               bool
	captureTimeout             time.Duration
	diskReservePercent         int
	placementWrites            int
	imageWarm                  bool
	// memoryLimit is the Go runtime's soft memory limit, for the log.
	memoryLimit string
}

func main() {
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if len(os.Args) > 1 && os.Args[1] == "mirror" {
		if err := mirrorMain(os.Args[2:]); err != nil {
			slog.Error("mirror failed", "err", err)
			os.Exit(1)
		}
		return
	}
	// --kubeconfig is registered by controller-runtime; without it the in-cluster config or $KUBECONFIG is used.
	var o options
	flag.StringVar(&o.healthAddr, "health-addr", ":8081", "address for /healthz and /readyz")
	flag.StringVar(&o.metricsAddr, "metrics-addr", ":8080", "address for /metrics, over plain HTTP; 0 turns it off")
	flag.StringVar(&o.namespace, "namespace", "", "the controller's namespace, which holds its leader-election Lease, mirror Jobs and the token Secrets they read; empty means the pod's own namespace")
	flag.StringVar(&o.nodeNamespace, "node-namespace", "", "the namespace where agents run reader pods and read the token Secrets of nodes that fetch from the origin. Agents may create pods there, so it must hold nothing else; empty means <namespace>-node")
	flag.StringVar(&o.hfEndpoint, "hf-endpoint", hf.DefaultBaseURL, "Hugging Face endpoint")
	flag.DurationVar(&o.revisionTTL, "revision-ttl", time.Hour, "how long a ModelRevision that no ModelCache uses is kept before it is deleted")
	flag.StringVar(&o.mirrorBucket, "mirror-bucket", "", "S3 bucket, in the nodes' region, that holds the regional mirror, which nodes then fetch from; empty turns mirroring off, and nodes fetch from Hugging Face")
	flag.StringVar(&o.mirrorPrefix, "mirror-prefix", "modelwarm", "key prefix in the mirror bucket")
	flag.StringVar(&o.mirrorImage, "mirror-image", "", "controller image that mirror Jobs run; required with --mirror-bucket")
	flag.StringVar(&o.mirrorSA, "mirror-service-account", "modelwarm-mirror", "service account of mirror Jobs: it must read ModelRevisions and write the bucket")
	flag.StringVar(&o.mirrorNodeSelector, "mirror-node-selector", "", `node selector of mirror Jobs, as a JSON object such as {"kubernetes.io/os":"linux"}`)
	flag.StringVar(&o.mirrorTolerations, "mirror-tolerations", "", "tolerations of mirror Jobs, as a JSON list of Kubernetes tolerations")
	flag.StringVar(&o.webhookName, "webhook-name", "", "name of the pod webhook's MutatingWebhookConfiguration and Service; the controller keeps its certificate in a Secret of that name. Empty turns the webhook off, as outside the cluster, where the API server cannot reach it")
	flag.BoolVar(&o.coldstartReadLogs, "coldstart-read-logs", true, "read the engine's log once for each pod that uses a model, to split its start into engine phases; needs get on pods/log in every namespace")
	flag.BoolVar(&o.compileCache, "compile-cache", false, "give the engine container of a pod whose ModelCache says compileCache: Capture a writable compile cache volume; off, the webhook refuses every writable modelwarm.io volume")
	flag.DurationVar(&o.captureTimeout, "compile-capture-timeout", compile.DefaultTimeout, "how long after a pod's containers are ready its compile cache readiness gate waits for the agent's capture before it opens without one")
	flag.BoolVar(&o.imageWarm, "image-warm", false, "list the images of each ModelCache that targets a node in that node's NodeCache, for its agent to pull while it fetches the model, and keep the node's warming taint while a pull runs; off, no node lists an image")
	flag.IntVar(&o.diskReservePercent, "disk-reserve-percent", 20, "share of each node's store filesystem, 0 to 100, that placement leaves free: a node gets a revision only if it fits beside the reserve. Keep it above the kubelet's eviction thresholds when the store shares the kubelet's or containerd's filesystem; 0 suits a store on its own filesystem")
	flag.IntVar(&o.placementWrites, "placement-writes", placement.DefaultWrites, "most writes placement keeps in flight at once: Node labels and taints, NodeCache specs, ModelCache statuses")
	flag.Parse()
	o.memoryLimit = setMemoryLimit()
	if err := run(o); err != nil {
		slog.Error("controller exited", "err", err)
		os.Exit(1)
	}
}

func scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		panic(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		panic(err)
	}
	return s
}

// mirrorConfig parses the mirror flags. Mirroring is off, and the Config holds only the namespaces, without a bucket.
func mirrorConfig(o options, namespace string) (mirror.Config, error) {
	nodeNamespace := cmp.Or(o.nodeNamespace, namespace+"-node")
	if nodeNamespace == namespace {
		return mirror.Config{}, errors.New("--node-namespace must differ from --namespace: agents may create pods there, as any of its service accounts")
	}
	if o.mirrorBucket == "" {
		return mirror.Config{Namespace: namespace, NodeNamespace: nodeNamespace}, nil
	}
	if o.mirrorImage == "" {
		return mirror.Config{}, errors.New("--mirror-image is required with --mirror-bucket")
	}
	loc, err := s3.NewLocation(o.mirrorBucket, o.mirrorPrefix)
	if err != nil {
		return mirror.Config{}, err
	}
	cfg := mirror.Config{Location: loc, Namespace: namespace, NodeNamespace: nodeNamespace, Image: o.mirrorImage, ServiceAccount: o.mirrorSA, HFEndpoint: o.hfEndpoint}
	if o.mirrorNodeSelector != "" {
		if err := json.Unmarshal([]byte(o.mirrorNodeSelector), &cfg.NodeSelector); err != nil {
			return mirror.Config{}, fmt.Errorf("--mirror-node-selector: %w", err)
		}
	}
	if o.mirrorTolerations != "" {
		var t []corev1.Toleration
		if err := json.Unmarshal([]byte(o.mirrorTolerations), &t); err != nil {
			return mirror.Config{}, fmt.Errorf("--mirror-tolerations: %w", err)
		}
		cfg.Tolerations = t
	}
	return cfg, nil
}

func run(o options) error {
	if o.diskReservePercent < 0 || o.diskReservePercent > 100 {
		return fmt.Errorf("--disk-reserve-percent is %d, want 0 to 100", o.diskReservePercent)
	}
	if o.captureTimeout <= 0 {
		return fmt.Errorf("--compile-capture-timeout is %s, want more than 0", o.captureTimeout)
	}
	if o.placementWrites < 1 {
		return fmt.Errorf("--placement-writes is %d, want at least 1", o.placementWrites)
	}
	namespace := o.namespace
	if namespace == "" {
		b, err := os.ReadFile(inClusterNamespaceFile)
		if err != nil {
			return fmt.Errorf("--namespace is required outside a pod: %w", err)
		}
		namespace = strings.TrimSpace(string(b))
	}
	mirrorCfg, err := mirrorConfig(o, namespace)
	if err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	cfg.WarningHandlerWithContext = apiwarn.New(slog.Default())
	byObject := map[client.Object]cache.ByObject{&corev1.Pod{}: coldstart.PodCache()}
	if mirrorCfg.Mirroring() {
		// Mirror Jobs live in the controller's namespace, where its Role may watch them.
		byObject[&batchv1.Job{}] = cache.ByObject{
			Namespaces: map[string]cache.Config{namespace: {}},
			Label:      mirror.JobSelector(),
		}
	}
	certs := &webhook.Certs{Namespace: namespace, Name: o.webhookName, Now: time.Now, Log: ctrl.Log.WithName("webhook-certs")}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		// Starts only once something is registered on it.
		WebhookServer: ctrlwebhook.NewServer(ctrlwebhook.Options{TLSOpts: []func(*tls.Config){func(c *tls.Config) {
			c.GetCertificate = certs.GetCertificate
		}}}),
		Scheme: scheme(),
		// No reconciler reads managedFields, which are half of a NodeCache's bytes.
		Cache:                         cache.Options{ByObject: byObject, DefaultTransform: cache.TransformStripManagedFields()},
		HealthProbeBindAddress:        o.healthAddr,
		Metrics:                       metricsserver.Options{BindAddress: o.metricsAddr},
		LeaderElection:                true,
		LeaderElectionID:              "modelwarm-controller",
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("caches", cachesSynced(mgr.GetCache())); err != nil {
		return err
	}
	ctx := ctrl.SetupSignalHandler()
	if err := modelcache.IndexResolvedRevision(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}
	r := &modelcache.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		HF:        hf.Client{HTTP: &http.Client{Timeout: time.Minute}, BaseURL: o.hfEndpoint},
		Now:       time.Now,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&modelcache.GC{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), TTL: o.revisionTTL, Now: time.Now}).SetupWithManager(mgr); err != nil {
		return err
	}
	// The one mode switch: nodes fetch from the mirror when there is a bucket, and from the origin otherwise.
	src, mirrorURI := v1alpha1.SourceOrigin, "off"
	if mirrorCfg.Mirroring() {
		src, mirrorURI = v1alpha1.SourceMirror, mirrorCfg.Location.URI()
	}
	if err := (&placement.Reconciler{Client: mgr.GetClient(), Source: src, DiskReservePercent: o.diskReservePercent, ImageWarm: o.imageWarm, Writes: o.placementWrites, Now: time.Now}).SetupWithManager(mgr); err != nil {
		return err
	}
	metrics.Registry.MustRegister(placement.Collector{Reader: mgr.GetClient()})
	kube, err := kubernetes.NewForConfigAndClient(cfg, mgr.GetHTTPClient())
	if err != nil {
		return err
	}
	if err := coldstart.New(mgr.GetClient(), kube, o.coldstartReadLogs, time.Now, metrics.Registry).SetupWithManager(mgr); err != nil {
		return err
	}
	// It runs with the compile cache off too, so that pods admitted while it was on still get their gates opened.
	if err := (&compile.Reconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Timeout: o.captureTimeout, Now: time.Now}).SetupWithManager(mgr); err != nil {
		return err
	}
	m := &mirror.Reconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Config: mirrorCfg, Now: time.Now}
	if err := m.SetupWithManager(mgr); err != nil {
		return err
	}
	if o.webhookName != "" {
		if err := setupWebhook(ctx, mgr, certs, o.compileCache); err != nil {
			return fmt.Errorf("pod webhook: %w", err)
		}
	}
	slog.Info("modelwarm controller starting", "version", version, "namespace", namespace, "nodeNamespace", mirrorCfg.NodeNamespace, "hfEndpoint", o.hfEndpoint,
		"revisionTTL", o.revisionTTL, "mirror", mirrorURI, "nodesFetchFrom", src, "webhook", o.webhookName != "", "coldstartReadLogs", o.coldstartReadLogs,
		"compileCache", o.compileCache, "captureTimeout", o.captureTimeout, "diskReservePercent", o.diskReservePercent, "placementWrites", o.placementWrites, "imageWarm", o.imageWarm, "goMemoryLimit", o.memoryLimit)
	return mgr.Start(ctx)
}

// cgroupMemoryMax is the container's memory limit under cgroup v2.
const cgroupMemoryMax = "/sys/fs/cgroup/memory.max"

// setMemoryLimit sets the Go runtime's soft memory limit to 90% of the container's, so the collector runs harder as the
// heap nears the limit, before the kernel kills the process. A GOMEMLIMIT in the environment wins. It returns the
// limit in force, or "none".
func setMemoryLimit() string {
	if v := os.Getenv("GOMEMLIMIT"); v != "" {
		return v
	}
	b, err := os.ReadFile(cgroupMemoryMax)
	if err != nil {
		return "none"
	}
	limit, ok := memoryLimit(string(b))
	if !ok {
		return "none"
	}
	debug.SetMemoryLimit(limit)
	return strconv.FormatInt(limit, 10)
}

// memoryLimit is 90% of a cgroup memory.max, which is "max" when the container has no limit.
func memoryLimit(memoryMax string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(memoryMax), 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n / 10 * 9, true
}

// cachesSynced fails until the manager's informers have synced. The manager starts its HTTP servers, the webhook's
// included, before its caches, and a webhook read before the sync waits for it past the admission request's timeout.
// The check answers within cacheSyncWait, well inside the kubelet's probe timeout.
func cachesSynced(c interface{ WaitForCacheSync(context.Context) bool }) healthz.Checker {
	return func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), cacheSyncWait)
		defer cancel()
		if !c.WaitForCacheSync(ctx) {
			return errors.New("informer caches have not synced")
		}
		return nil
	}
}

// setupWebhook serves the pod webhook on every replica. The certificate is ready before the server starts, and the
// replica reports ready once the server answers and, through the caches check, the informers it reads have synced.
func setupWebhook(ctx context.Context, mgr ctrl.Manager, certs *webhook.Certs, compileCache bool) error {
	certs.Reader, certs.Writer = mgr.GetAPIReader(), mgr.GetClient()
	if err := certs.Sync(ctx); err != nil {
		return err
	}
	if err := mgr.Add(certs); err != nil {
		return err
	}
	// A replica that does not lead runs no reconciler, so these informers would otherwise start on the first pod.
	for _, o := range []client.Object{&v1alpha1.ModelCache{}, &v1alpha1.ModelRevision{}} {
		if _, err := mgr.GetCache().GetInformer(ctx, o, cache.BlockUntilSynced(false)); err != nil {
			return err
		}
	}
	mgr.GetWebhookServer().Register(webhook.Path, admission.WithDefaulter(mgr.GetScheme(), webhook.NewPods(mgr.GetClient(), metrics.Registry, compileCache)))
	return mgr.AddReadyzCheck("webhook", mgr.GetWebhookServer().StartedChecker())
}
