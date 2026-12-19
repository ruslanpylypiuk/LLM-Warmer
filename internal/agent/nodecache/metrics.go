package nodecache

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// scrapeTimeout bounds the wait for an informer that has not synced yet.
const scrapeTimeout = 5 * time.Second

var (
	freeDesc = prometheus.NewDesc("modelwarm_store_free_bytes",
		"Free space of the node store's filesystem.", nil, nil)
	mountsDesc = prometheus.NewDesc("modelwarm_mounts",
		"Pods on the node that mount a revision.", []string{"rev"}, nil)
	fetchDesc = prometheus.NewDesc("modelwarm_fetch_duration_seconds",
		"How long the last fetch of a revision took on the node, in whole seconds. Absent below one.", []string{"rev"}, nil)
)

func (r *Reconciler) Describe(ch chan<- *prometheus.Desc) {
	r.fetcher.fetchedBytes.Describe(ch)
	r.fetcher.verifyFailures.Describe(ch)
	ch <- freeDesc
	ch <- mountsDesc
	ch <- fetchDesc
}

// Collect reports the fetches of this process, the disk, and, per revision, what the NodeCache's status says now, so a
// revision that left the node leaves no series.
func (r *Reconciler) Collect(ch chan<- prometheus.Metric) {
	r.fetcher.fetchedBytes.Collect(ch)
	r.fetcher.verifyFailures.Collect(ch)
	logger := ctrl.Log.WithName("metrics")
	if _, free, err := r.store.Usage(); err != nil {
		logger.Error(err, "read the store's disk usage")
	} else {
		ch <- prometheus.MustNewConstMetric(freeDesc, prometheus.GaugeValue, float64(free))
	}
	ctx, cancel := context.WithTimeout(context.Background(), scrapeTimeout)
	defer cancel()
	var nc v1alpha1.NodeCache
	if err := r.client.Get(ctx, client.ObjectKey{Name: r.cfg.NodeName}, &nc); err != nil {
		// A node that was never given a revision has no NodeCache, and the metrics server starts before the informers.
		var notStarted *ctrlcache.ErrCacheNotStarted
		if !apierrors.IsNotFound(err) && !errors.As(err, &notStarted) {
			logger.Error(err, "get NodeCache")
		}
		return
	}
	for _, s := range nc.Status.Revisions {
		ch <- prometheus.MustNewConstMetric(mountsDesc, prometheus.GaugeValue, float64(s.InUse), s.Name)
		if s.FetchSeconds > 0 {
			ch <- prometheus.MustNewConstMetric(fetchDesc, prometheus.GaugeValue, float64(s.FetchSeconds), s.Name)
		}
	}
}
