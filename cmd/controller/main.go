// Command controller is the ModelWarm control plane: revision resolution, placement, node labels, pod webhook.
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
)

var version = "dev"

func main() {
	// --kubeconfig is registered by controller-runtime; without it the in-cluster config or $KUBECONFIG is used.
	healthAddr := flag.String("health-addr", ":8081", "address for /healthz and /readyz")
	leaseNamespace := flag.String("leader-election-namespace", "", "namespace of the leader-election Lease; empty means the pod's own namespace")
	hfEndpoint := flag.String("hf-endpoint", hf.DefaultBaseURL, "Hugging Face endpoint")
	revisionTTL := flag.Duration("revision-ttl", time.Hour, "how long a ModelRevision that no ModelCache uses is kept before it is deleted")
	flag.Parse()
	ctrl.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	if err := run(*healthAddr, *leaseNamespace, *hfEndpoint, *revisionTTL); err != nil {
		slog.Error("controller exited", "err", err)
		os.Exit(1)
	}
}

func run(healthAddr, leaseNamespace, hfEndpoint string, revisionTTL time.Duration) error {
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
		Scheme:                        scheme,
		HealthProbeBindAddress:        healthAddr,
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		LeaderElection:                true,
		LeaderElectionID:              "modelwarm-controller",
		LeaderElectionNamespace:       leaseNamespace,
		LeaderElectionReleaseOnCancel: true,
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
	if err := modelcache.IndexResolvedRevision(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}
	r := &modelcache.Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		HF:        hf.Client{HTTP: &http.Client{Timeout: time.Minute}, BaseURL: hfEndpoint},
		Now:       time.Now,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&modelcache.GC{Client: mgr.GetClient(), TTL: revisionTTL, Now: time.Now}).SetupWithManager(mgr); err != nil {
		return err
	}
	slog.Info("modelwarm controller starting", "version", version, "hfEndpoint", hfEndpoint, "revisionTTL", revisionTTL)
	return mgr.Start(ctx)
}
