package apiwarn

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestHandler(t *testing.T) {
	var buf bytes.Buffer
	h := New(slog.New(slog.NewTextHandler(&buf, nil)))
	ctx := context.Background()
	for range 3 {
		h.HandleWarningHeaderWithContext(ctx, 299, "-", `unknown field "status.gpu"`)
	}
	h.HandleWarningHeaderWithContext(ctx, 299, "-", "v1 Example is deprecated")
	h.HandleWarningHeaderWithContext(ctx, 199, "-", "not an API server warning")
	h.HandleWarningHeaderWithContext(ctx, 299, "-", "")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("logged %d lines, want one per distinct warning:\n%s", len(lines), buf.String())
	}
	for _, want := range []string{"level=ERROR", "CRDs are older than the binary", "kubectl apply --server-side", `status.gpu`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("unknown field line %q does not contain %q", lines[0], want)
		}
	}
	if !strings.Contains(lines[1], "level=WARN") || !strings.Contains(lines[1], "deprecated") {
		t.Errorf("other warning line %q, want it at WARN", lines[1])
	}
}
