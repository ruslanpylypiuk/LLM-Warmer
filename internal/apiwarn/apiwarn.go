// Package apiwarn logs the warnings the API server sends back with its responses.
package apiwarn

import (
	"context"
	"log/slog"
	"strings"
	"sync"
)

// Handler logs each distinct warning once. The API server warns of an unknown field when it drops a field the binary
// wrote, which happens when the cluster's CRDs are older than the binary, since helm upgrade never updates them. That
// one is an error: the field's data is lost on every write.
type Handler struct {
	log  *slog.Logger
	mu   sync.Mutex
	seen map[string]bool
}

func New(log *slog.Logger) *Handler {
	return &Handler{log: log, seen: map[string]bool{}}
}

// HandleWarningHeaderWithContext implements rest.WarningHandlerWithContext.
func (h *Handler) HandleWarningHeaderWithContext(_ context.Context, code int, _ string, message string) {
	if code != 299 || message == "" {
		return
	}
	h.mu.Lock()
	seen := h.seen[message]
	h.seen[message] = true
	h.mu.Unlock()
	if seen {
		return
	}
	if strings.Contains(message, "unknown field") {
		h.log.Error("the API server dropped a field this binary wrote: the cluster's CRDs are older than the binary. "+
			"Apply the chart's CRDs with kubectl apply --server-side --force-conflicts -f charts/modelwarm/crds/", "warning", message)
		return
	}
	h.log.Warn("API server warning", "warning", message)
}
