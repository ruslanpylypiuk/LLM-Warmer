package placement

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// scrapeTimeout bounds the wait for an informer that has not synced yet.
const scrapeTimeout = 5 * time.Second

var (
	nodesDesc = prometheus.NewDesc("modelwarm_cache_nodes",
		"Nodes a ModelCache targets, by the phase of the model there. Pending includes nodes waiting for their wave. NoRoom is the matching nodes with no room for the model, which it does not target. Silent is the matching nodes it does not count because their agent has not reported.",
		[]string{"namespace", "cache", "phase"}, nil)
	timeToReadyDesc = prometheus.NewDesc("modelwarm_cache_time_to_ready_seconds",
		"Time from the creation of a ModelCache until it was first Ready: every node it targeted held the model, and no matching node lacked room for it.",
		[]string{"namespace", "cache"}, nil)
)

// Collector reports the placement in each ModelCache's status. It reads the informer cache at scrape time, so a deleted
// cache leaves no series, and every replica reports the same values.
type Collector struct {
	Reader client.Reader
}

func (Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- nodesDesc
	ch <- timeToReadyDesc
}

func (c Collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), scrapeTimeout)
	defer cancel()
	var caches v1alpha1.ModelCacheList
	if err := c.Reader.List(ctx, &caches); err != nil {
		// The metrics server starts before the informers do.
		var notStarted *ctrlcache.ErrCacheNotStarted
		if !errors.As(err, &notStarted) {
			ctrl.Log.WithName("metrics").Error(err, "list ModelCaches")
		}
		return
	}
	for _, mc := range caches.Items {
		n := mc.Status.Nodes
		for phase, v := range map[string]int32{
			string(v1alpha1.PhasePending):  n.Desired - n.Ready - n.Fetching - n.Failed,
			string(v1alpha1.PhaseFetching): n.Fetching,
			string(v1alpha1.PhaseReady):    n.Ready,
			string(v1alpha1.PhaseFailed):   n.Failed,
			ReasonNoRoom:                   n.NoRoom,
			"Silent":                       n.Silent,
		} {
			ch <- prometheus.MustNewConstMetric(nodesDesc, prometheus.GaugeValue, float64(v), mc.Namespace, mc.Name, phase)
		}
		if at := mc.Status.ReadyAt; at != nil {
			ch <- prometheus.MustNewConstMetric(timeToReadyDesc, prometheus.GaugeValue,
				max(0, at.Sub(mc.CreationTimestamp.Time).Seconds()), mc.Namespace, mc.Name)
		}
	}
}
