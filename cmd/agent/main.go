// Command agent runs on every GPU node. It makes the node store hold the revisions in the node's NodeCache, fetching
// them from the regional mirror with the node's own cloud identity, reports them in the NodeCache's status, and is the
// node's CSI plugin that mounts them into pods.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/csi"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/nodecache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

var version = "dev"

type options struct {
	healthAddr, storeDir, nodeName, csiSocket, kubeletDir string
	workers                                               int
}

func main() {
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	// --kubeconfig is registered by controller-runtime; without it the in-cluster config or $KUBECONFIG is used.
	var o options
	flag.StringVar(&o.healthAddr, "health-addr", ":8081", "address for /healthz and /readyz")
	flag.StringVar(&o.storeDir, "store-dir", "/var/lib/modelwarm", "node store root")
	flag.StringVar(&o.nodeName, "node-name", os.Getenv("NODE_NAME"), "this node's name, which is also its NodeCache's name")
	flag.IntVar(&o.workers, "workers", store.DefaultWorkers, "concurrent range reads from the mirror, across all revisions")
	flag.StringVar(&o.csiSocket, "csi-socket", "/csi/csi.sock", "unix socket the CSI node plugin listens on")
	flag.StringVar(&o.kubeletDir, "kubelet-dir", "/var/lib/kubelet", "the kubelet's root dir, mounted at the same path in the agent")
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
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&v1alpha1.NodeCache{}: {Field: fields.OneTermEqualSelector("metadata.name", o.nodeName)},
		}},
		HealthProbeBindAddress: o.healthAddr,
		Metrics:                metricsserver.Options{BindAddress: "0"},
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
	s3client, err := s3.LoadClient(ctx)
	if err != nil {
		return err
	}
	mirror := func(loc s3.Location) source.Source { return s3.New(s3client, loc, s3.Options{}) }
	var r *nodecache.Reconciler
	plugin := csi.New(st, mgr.GetClient(), csi.Kernel{}, csi.NoWarm{}, func() { r.Wake() },
		csi.Config{NodeName: o.nodeName, StoreDir: o.storeDir, KubeletDir: o.kubeletDir, Version: version}, ctrl.Log.WithName("csi"))
	r = nodecache.New(ctx, mgr.GetClient(), st, mirror,
		nodecache.Config{NodeName: o.nodeName, Workers: o.workers, DiskReadBps: diskBps, InUse: plugin.InUse}, time.Now)
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error { return plugin.Serve(ctx, o.csiSocket) })); err != nil {
		return err
	}
	slog.Info("modelwarm agent starting", "version", version, "node", o.nodeName, "storeDir", o.storeDir, "workers", o.workers,
		"csiSocket", o.csiSocket, "kubeletDir", o.kubeletDir)
	return mgr.Start(ctx)
}
