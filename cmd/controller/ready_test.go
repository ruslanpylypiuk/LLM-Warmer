package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/healthz"
)

// syncingCache is a cache whose informers have synced once synced is set. Until then WaitForCacheSync blocks until its
// context ends, as the manager's cache does.
type syncingCache struct{ synced atomic.Bool }

func (c *syncingCache) WaitForCacheSync(ctx context.Context) bool {
	if c.synced.Load() {
		return true
	}
	<-ctx.Done()
	return false
}

// A replica must not join the webhook Service before its informers have synced: the webhook reads them, and a read
// that waits for the sync outlasts the admission request.
func TestReadyOnlyOnceCachesHaveSynced(t *testing.T) {
	c := &syncingCache{}
	srv := httptest.NewServer(&healthz.Handler{Checks: map[string]healthz.Checker{"caches": cachesSynced(c)}})
	t.Cleanup(srv.Close)
	probe := func() (int, time.Duration) {
		t.Helper()
		start := time.Now()
		resp, err := http.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, time.Since(start)
	}

	// The kubelet's probe gives up after a second by default, and a timeout must not be the only answer.
	if code, took := probe(); code != http.StatusInternalServerError || took > 500*time.Millisecond {
		t.Errorf("before the sync: /readyz = %d after %v, want 500 within 500ms", code, took)
	}
	c.synced.Store(true)
	if code, _ := probe(); code != http.StatusOK {
		t.Errorf("after the sync: /readyz = %d, want 200", code)
	}
}
