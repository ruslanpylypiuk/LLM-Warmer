// Command controller is the ModelWarm control plane: revision resolution, origin tokens and the optional regional
// mirror, placement, node labels, pod webhook. "controller mirror" is the body of a mirror Job.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/mirror"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/placement"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/hf"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
)

var version = "dev"

const inClusterNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

type options struct {
	healthAddr, namespace, hfEndpoint string
	revisionTTL                       time.Duration
	mirrorBucket, mirrorPrefix        string
	mirrorImage, mirrorSA             string
	mirrorNodeSelector                string
	mirrorTolerations                 string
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
	flag.StringVar(&o.namespace, "namespace", "", "the controller's namespace, which holds its leader-election Lease, the token Secrets that nodes or mirror Jobs read, and mirror Jobs; empty means the pod's own namespace")
	flag.StringVar(&o.hfEndpoint, "hf-endpoint", hf.DefaultBaseURL, "Hugging Face endpoint")
	flag.DurationVar(&o.revisionTTL, "revision-ttl", time.Hour, "how long a ModelRevision that no ModelCache uses is kept before it is deleted")
	flag.StringVar(&o.mirrorBucket, "mirror-bucket", "", "S3 bucket, in the nodes' region, that holds the regional mirror, which nodes then fetch from; empty turns mirroring off, and nodes fetch from Hugging Face")
	flag.StringVar(&o.mirrorPrefix, "mirror-prefix", "modelwarm", "key prefix in the mirror bucket")
	flag.StringVar(&o.mirrorImage, "mirror-image", "", "controller image that mirror Jobs run; required with --mirror-bucket")
	flag.StringVar(&o.mirrorSA, "mirror-service-account", "modelwarm-mirror", "service account of mirror Jobs: it must read ModelRevisions and write the bucket")
	flag.StringVar(&o.mirrorNodeSelector, "mirror-node-selector", "", `node selector of mirror Jobs, as a JSON object such as {"kubernetes.io/os":"linux"}`)
	flag.StringVar(&o.mirrorTolerations, "mirror-tolerations", "", "tolerations of mirror Jobs, as a JSON list of Kubernetes tolerations")
	flag.Parse()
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

// mirrorConfig parses the mirror flags. Mirroring is off, and the Config holds only the namespace, without a bucket.
func mirrorConfig(o options, namespace string) (mirror.Config, error) {
	if o.mirrorBucket == "" {
		return mirror.Config{Namespace: namespace}, nil
	}
	if o.mirrorImage == "" {
		return mirror.Config{}, errors.New("--mirror-image is required with --mirror-bucket")
	}
	loc, err := s3.NewLocation(o.mirrorBucket, o.mirrorPrefix)
	if err != nil {
		return mirror.Config{}, err
	}
	cfg := mirror.Config{Location: loc, Namespace: namespace, Image: o.mirrorImage, ServiceAccount: o.mirrorSA, HFEndpoint: o.hfEndpoint}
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
	cacheOpts := cache.Options{}
	if mirrorCfg.Mirroring() {
		// Mirror Jobs live in the controller's namespace, where its Role may watch them.
		cacheOpts.ByObject = map[client.Object]cache.ByObject{&batchv1.Job{}: {
			Namespaces: map[string]cache.Config{namespace: {}},
			Label:      mirror.JobSelector(),
		}}
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                        scheme(),
		Cache:                         cacheOpts,
		HealthProbeBindAddress:        o.healthAddr,
		Metrics:                       metricsserver.Options{BindAddress: "0"},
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
		HF:        hf.Client{HTTP: &http.Client{Timeout: time.Minute}, BaseURL: o.hfEndpoint},
		Now:       time.Now,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&modelcache.GC{Client: mgr.GetClient(), TTL: o.revisionTTL, Now: time.Now}).SetupWithManager(mgr); err != nil {
		return err
	}
	// The one mode switch: nodes fetch from the mirror when there is a bucket, and from the origin otherwise.
	src, mirrorURI := v1alpha1.SourceOrigin, "off"
	if mirrorCfg.Mirroring() {
		src, mirrorURI = v1alpha1.SourceMirror, mirrorCfg.Location.URI()
	}
	if err := (&placement.Reconciler{Client: mgr.GetClient(), Source: src, Now: time.Now}).SetupWithManager(mgr); err != nil {
		return err
	}
	m := &mirror.Reconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Config: mirrorCfg, Now: time.Now}
	if err := m.SetupWithManager(mgr); err != nil {
		return err
	}
	slog.Info("modelwarm controller starting", "version", version, "namespace", namespace, "hfEndpoint", o.hfEndpoint,
		"revisionTTL", o.revisionTTL, "mirror", mirrorURI, "nodesFetchFrom", src)
	return mgr.Start(ctx)
}
