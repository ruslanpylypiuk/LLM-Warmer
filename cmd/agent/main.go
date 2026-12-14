// Command agent runs on every GPU node: node store, fetcher, CSI node service.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/health"
)

var version = "dev"

func main() {
	healthAddr := flag.String("health-addr", ":8081", "address for /healthz and /readyz")
	storeDir := flag.String("store-dir", "/var/lib/modelwarm", "node store root")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	slog.Info("modelwarm agent starting", "version", version, "node", os.Getenv("NODE_NAME"), "storeDir", *storeDir)
	if _, err := os.Stat(*storeDir); err != nil {
		slog.Error("store dir unavailable", "err", err)
		os.Exit(1)
	}
	h := health.New(*healthAddr)
	h.SetReady(true)
	if err := h.Run(ctx); err != nil {
		slog.Error("agent exited", "err", err)
		os.Exit(1)
	}
}
