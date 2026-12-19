// Command agent runs on every GPU node. It makes the node store hold the revisions in the node's NodeCache, fetching
// them from Hugging Face, or from the regional mirror with the node's own cloud identity, reports them in the
// NodeCache's status, and is the node's CSI plugin that mounts them into pods and warms them into the page cache.
// "agent warm" is the body of a reader pod.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/csi"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/nodecache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/warm"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

var version = "dev"

type options struct {
	healthAddr, metricsAddr                             string
	storeDir, nodeName, csiSocket, kubeletDir           string
	workers                                             int
	warmImage, storeHostDir, namespace, podName, podUID string
	hfEndpoint                                          string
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
	// --kubeconfig is registered by controller-runtime; without it the in-cluster config or $KUBECONFIG is used.
	var o options
	flag.StringVar(&o.healthAddr, "health-addr", ":8081", "address for /healthz and /readyz")
	flag.StringVar(&o.metricsAddr, "metrics-addr", ":8080", "address for /metrics, over plain HTTP; 0 turns it off")
	flag.StringVar(&o.storeDir, "store-dir", "/var/lib/modelwarm", "node store root")
	flag.StringVar(&o.nodeName, "node-name", os.Getenv("NODE_NAME"), "this node's name, which is also its NodeCache's name")
	flag.IntVar(&o.workers, "workers", store.DefaultWorkers, "concurrent range reads from the mirror or Hugging Face, across all revisions")
	flag.StringVar(&o.hfEndpoint, "hf-endpoint", hf.DefaultBaseURL, "Hugging Face endpoint, such as an in-house proxy of the Hub")
	flag.StringVar(&o.csiSocket, "csi-socket", "/csi/csi.sock", "unix socket the CSI node plugin listens on")
	flag.StringVar(&o.kubeletDir, "kubelet-dir", "/var/lib/kubelet", "the kubelet's root dir, mounted at the same path in the agent")
	flag.StringVar(&o.warmImage, "warm-image", "", "agent image that reader pods run to warm a mounted revision; empty turns warming off")
	flag.StringVar(&o.storeHostDir, "store-host-dir", "", "--store-dir as a path on the node, which reader pods mount; required with --warm-image")
	flag.StringVar(&o.namespace, "namespace", os.Getenv("POD_NAMESPACE"), "the agent's namespace, which holds its reader pods and the credentials Secrets its NodeCache names")
	flag.StringVar(&o.podName, "pod-name", os.Getenv("POD_NAME"), "the agent's pod, which owns its reader pods")
	flag.StringVar(&o.podUID, "pod-uid", os.Getenv("POD_UID"), "the agent pod's UID")
	flag.Parse()
	if err := run(o); err != nil {
		slog.Error("agent exited", "err", err)
		os.Exit(1)
	}
}

func run(o options) error {
	if o.nodeName == "" {
		return errors.New("--node-name or $NODE_NAME is required")
	}
	if o.workers < 1 {
		return errors.New("--workers must be at least 1")
	}
	if o.warmImage != "" && (o.storeHostDir == "" || o.namespace == "") {
		return errors.New("--warm-image needs --store-host-dir and --namespace")
	}
	st, err := store.Open(o.storeDir)
	if err != nil {
		return err
	}
	defer st.Close()
	// Measured before any fetch writes to the disk.
	start := time.Now()
	diskBps, err := nodecache.ProbeDisk(o.storeDir)
	if err != nil {
		slog.Warn("disk probe skipped", "err", err)
	} else {
		slog.Info("measured disk read throughput", "bytesPerSecond", diskBps, "seconds", time.Since(start).Seconds())
	}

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
	warmCfg := warm.Config{NodeName: o.nodeName, Namespace: o.namespace, Image: o.warmImage, StoreDir: o.storeDir, HostStoreDir: o.storeHostDir}
	if o.podName != "" && o.podUID != "" {
		warmCfg.Owner = &metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: o.podName, UID: types.UID(o.podUID)}
	}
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
	s3client := sync.OnceValues(func() (*awss3.Client, error) { return s3.LoadClient(ctx) })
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
	if o.warmImage != "" {
		w := warm.New(ctx, mgr.GetClient(), st, mgr.GetEventRecorder("modelwarm-agent"), func() { r.Wake() }, warmCfg, ctrl.Log.WithName("warm"))
		if err := w.SetupWithManager(mgr); err != nil {
			return err
		}
		warmer = w
	}
	plugin := csi.New(st, mgr.GetClient(), csi.Kernel{}, warmer, func() { r.Wake() },
		csi.Config{NodeName: o.nodeName, StoreDir: o.storeDir, KubeletDir: o.kubeletDir, Version: version}, ctrl.Log.WithName("csi"))
	r = nodecache.New(ctx, mgr.GetClient(), mgr.GetAPIReader(), st, mirror, nodecache.Config{
		NodeName: o.nodeName, Workers: o.workers, DiskReadBps: diskBps, InUse: plugin.InUse, Namespace: o.namespace, HF: origin,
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
		"hfEndpoint", o.hfEndpoint)
	return mgr.Start(ctx)
}

// warmMain reads a directory into the page cache, and writes how much it read and how long that took.
func warmMain(args []string) error {
	fs := flag.NewFlagSet("warm", flag.ContinueOnError)
	dir := fs.String("dir", "", "directory to read")
	workers := fs.Int("workers", 1, "files read at once. 1 reads them in name order, the order engines load shards in")
	resultFile := fs.String("result-file", "", "file to write the result to as JSON, such as the container's termination log")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("--dir is required")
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
