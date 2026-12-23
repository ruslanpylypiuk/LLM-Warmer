// Command agent runs on every GPU node. It makes the node store hold the revisions in the node's NodeCache, fetching
// them from Hugging Face, or from the regional mirror with the node's own cloud identity, reports them in the
// NodeCache's status, and is the node's CSI plugin that mounts them into pods and warms them into the page cache. It
// also gives pods compile cache volumes, stores them as trees when the NodeCache asks, keeps the trees it lists, and
// pulls the images it lists. "agent warm" is the body of a reader pod.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/compile"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/csi"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/nodecache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/nvidia"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/warm"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/apiwarn"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

var version = "dev"

// minCompileVolumeBytes is the smallest compile cache volume the agent makes, so that a size given in MiB by mistake
// fails at start and not at every mount.
const minCompileVolumeBytes = 16 << 20

type options struct {
	healthAddr, metricsAddr                   string
	storeDir, nodeName, csiSocket, kubeletDir string
	workers                                   int
	warmImage, storeHostDir, namespace        string
	hfEndpoint                                string
	compileVolumeBytes                        int64
	diskFloorPercent                          int
	pullDeadline                              time.Duration
}

func main() {
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if len(os.Args) > 1 && os.Args[1] == "warm" {
		if err := warmMain(os.Args[2:]); err != nil {
			slog.Error("warm failed", "err", err)
			os.Exit(1)
		}
		return
	}
	o, err := parseFlags(flag.CommandLine, os.Args[1:], os.Getenv)
	if err == nil {
		err = run(o)
	}
	if err != nil {
		slog.Error("agent exited", "err", err)
		os.Exit(1)
	}
}

// parseFlags reads the agent's flags from args into options. getenv supplies the defaults that come from the pod's
// environment.
func parseFlags(fs *flag.FlagSet, args []string, getenv func(string) string) (options, error) {
	// --kubeconfig is registered by controller-runtime; without it the in-cluster config or $KUBECONFIG is used.
	var o options
	fs.StringVar(&o.healthAddr, "health-addr", ":8081", "address for /healthz and /readyz")
	fs.StringVar(&o.metricsAddr, "metrics-addr", ":8080", "address for /metrics, over plain HTTP; 0 turns it off")
	fs.StringVar(&o.storeDir, "store-dir", "/var/lib/modelwarm", "node store root")
	fs.StringVar(&o.nodeName, "node-name", getenv("NODE_NAME"), "this node's name, which is also its NodeCache's name")
	fs.IntVar(&o.workers, "workers", store.DefaultWorkers, "concurrent range reads from the mirror or Hugging Face, across all revisions")
	fs.StringVar(&o.hfEndpoint, "hf-endpoint", hf.DefaultBaseURL, "Hugging Face endpoint, such as an in-house proxy of the Hub")
	fs.StringVar(&o.csiSocket, "csi-socket", "/csi/csi.sock", "unix socket the CSI node plugin listens on")
	fs.StringVar(&o.kubeletDir, "kubelet-dir", "/var/lib/kubelet", "the kubelet's root dir, mounted at the same path in the agent")
	fs.StringVar(&o.warmImage, "warm-image", "", "agent image that reader pods run to warm a mounted revision; empty turns warming off")
	fs.StringVar(&o.storeHostDir, "store-host-dir", "", "--store-dir as a path on the node, which reader pods mount; required with --warm-image")
	fs.Int64Var(&o.compileVolumeBytes, "compile-volume-bytes", 0, "size of each pod's compile cache volume, a cap the kernel enforces; 0 refuses every compile cache volume")
	fs.IntVar(&o.diskFloorPercent, "disk-floor-percent", store.DefaultFloorPercent, "share of the store's filesystem, 0 to 100, that the agent keeps free: it starts no fetch that would take the free space below it. Keep it below the controller's --disk-reserve-percent, or 0, which lets fetches take every free byte")
	fs.DurationVar(&o.pullDeadline, "image-pull-deadline", 15*time.Minute, "how long a pull reader may wait for its container to start before its image is Failed and pulled again after a backoff")
	fs.StringVar(&o.namespace, "namespace", "", "namespace that holds the reader pods and the credentials Secrets its NodeCache names. The agent may create pods there, so it must not be the controller's")
	err := fs.Parse(args)
	return o, err
}

// validate refuses options the agent cannot run with, before it touches the node.
func (o options) validate() error {
	if o.nodeName == "" {
		return errors.New("--node-name or $NODE_NAME is required")
	}
	if o.workers < 1 {
		return errors.New("--workers must be at least 1")
	}
	if o.warmImage != "" && (o.storeHostDir == "" || o.namespace == "") {
		return errors.New("--warm-image needs --store-host-dir and --namespace")
	}
	// A pull reader's activeDeadlineSeconds counts whole seconds.
	if o.pullDeadline < time.Second {
		return errors.New("--image-pull-deadline must be at least 1s")
	}
	if o.compileVolumeBytes != 0 && o.compileVolumeBytes < minCompileVolumeBytes {
		return fmt.Errorf("--compile-volume-bytes must be 0 or at least %d", minCompileVolumeBytes)
	}
	return nil
}

func run(o options) error {
	if err := o.validate(); err != nil {
		return err
	}
	st, err := store.OpenWith(o.storeDir, store.Options{FloorPercent: o.diskFloorPercent})
	if err != nil {
		return err
	}
	defer st.Close()
	trees, err := compile.Open(o.storeDir)
	if err != nil {
		return err
	}
	// Read before a probe writes its file there.
	diskProbed := nodecache.DiskProbed(o.storeDir)

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	cfg.WarningHandlerWithContext = apiwarn.New(slog.Default())
	warmCfg := warm.Config{NodeName: o.nodeName, Namespace: o.namespace, Image: o.warmImage, StoreDir: o.storeDir, HostStoreDir: o.storeHostDir}
	byObject := map[client.Object]cache.ByObject{
		&v1alpha1.NodeCache{}: {Field: fields.OneTermEqualSelector("metadata.name", o.nodeName)},
	}
	if o.warmImage != "" {
		byObject[&corev1.Pod{}] = warmCfg.PodCache()
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Cache:                  cache.Options{ByObject: byObject},
		HealthProbeBindAddress: o.healthAddr,
		Metrics:                metricsserver.Options{BindAddress: o.metricsAddr},
	})
	if err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	ctx := ctrl.SetupSignalHandler()
	// Loaded at the first mirror read, so a node that only reads Hugging Face needs no cloud configuration.
	s3client := s3.LazyClient(func() (*awss3.Client, error) { return s3.LoadClient(ctx) })
	mirror := func(loc s3.Location) (source.Source, error) {
		c, err := s3client()
		if err != nil {
			return nil, err
		}
		return s3.New(c, loc, s3.Options{}), nil
	}
	// No client timeout: a chunk read streams up to 64 MiB. The response header timeout catches a hung origin.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = time.Minute
	transport.MaxIdleConnsPerHost = o.workers
	origin := hf.Client{HTTP: &http.Client{Transport: transport}, BaseURL: o.hfEndpoint}
	var r *nodecache.Reconciler
	var warmer csi.Warmer = csi.NoWarm{}
	var pulls nodecache.Pulls
	rec := mgr.GetEventRecorder("modelwarm-agent")
	if o.warmImage != "" {
		w := warm.New(ctx, mgr.GetClient(), st, rec, func() { r.Wake() }, warmCfg, ctrl.Log.WithName("warm"))
		if err := w.SetupWithManager(mgr); err != nil {
			return err
		}
		warmer = w
		pulls = warm.NewPuller(mgr.GetClient(), mgr.GetAPIReader(), warmCfg, o.pullDeadline)
	}
	gpu := func() (*v1alpha1.NodeGPU, error) { return nvidia.Read(nvidia.Dir) }
	plugin := csi.New(st, mgr.GetClient(), mgr.GetAPIReader(), csi.Kernel{}, warmer, func() { r.Wake() },
		csi.Config{NodeName: o.nodeName, StoreDir: o.storeDir, KubeletDir: o.kubeletDir, CompileVolumeBytes: o.compileVolumeBytes,
			Trees: trees, GPU: gpu, Version: version},
		ctrl.Log.WithName("csi"))
	r = nodecache.New(ctx, mgr.GetClient(), mgr.GetAPIReader(), st, mirror, nodecache.Config{
		NodeName: o.nodeName, Workers: o.workers, InUse: plugin.InUse, Namespace: o.namespace, HF: origin,
		ProbeDisk: func() (int64, error) { return nodecache.ProbeDisk(o.storeDir) }, DiskProbed: diskProbed,
		GPU: gpu, Trees: trees, Capture: plugin.Capture, Pulls: pulls, PullDeadline: o.pullDeadline, Events: rec,
	}, time.Now)
	metrics.Registry.MustRegister(r)
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { return plugin.Serve(ctx, o.csiSocket) })); err != nil {
		return err
	}
	slog.Info("modelwarm agent starting", "version", version, "node", o.nodeName, "storeDir", o.storeDir, "workers", o.workers,
		"csiSocket", o.csiSocket, "kubeletDir", o.kubeletDir, "warmImage", o.warmImage, "storeHostDir", o.storeHostDir,
		"hfEndpoint", o.hfEndpoint, "compileVolumeBytes", o.compileVolumeBytes, "diskFloorPercent", o.diskFloorPercent,
		"imagePullDeadline", o.pullDeadline)
	return mgr.Start(ctx)
}

// warmMain reads a directory into the page cache, and writes how much it read and how long that took. With --image it
// only opens an image volume's root: a pull reader's container starts once the kubelet has pulled the image.
func warmMain(args []string) error {
	fs := flag.NewFlagSet("warm", flag.ContinueOnError)
	dir := fs.String("dir", "", "directory to read")
	image := fs.String("image", "", "root of an image volume to open, reading nothing")
	workers := fs.Int("workers", 1, "files read at once. 1 reads them in name order, the order engines load shards in")
	resultFile := fs.String("result-file", "", "file to write the result to as JSON, such as the container's termination log")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case *image != "" && *dir != "":
		return errors.New("--image and --dir exclude each other")
	case *image != "":
		return openImage(*image)
	case *dir == "":
		return errors.New("--dir or --image is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	start := time.Now()
	n, err := store.Warm(ctx, *dir, *workers)
	res := warm.Result{Bytes: n, Seconds: time.Since(start).Seconds()}
	slog.Info("warm read", "dir", *dir, "bytes", res.Bytes, "seconds", res.Seconds, "bytesPerSecond", int64(float64(n)/res.Seconds), "err", err)
	if err != nil {
		return err
	}
	if *resultFile == "" {
		return nil
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return os.WriteFile(*resultFile, b, 0o644)
}

// openImage checks that root is a directory. It reads nothing, as an image's root need not be readable by the
// reader's user: stat needs no permission on root itself.
func openImage(root string) error {
	fi, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", root)
	}
	slog.Info("image volume opened", "dir", root)
	return nil
}
