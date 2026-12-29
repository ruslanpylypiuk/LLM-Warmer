package main

import (
	"strings"
	"testing"
)

func TestNodeNamespace(t *testing.T) {
	for _, tc := range []struct{ flag, want, err string }{
		{"", "modelwarm-system-node", ""},
		{"warm-readers", "warm-readers", ""},
		{"modelwarm-system", "", "must differ"},
	} {
		cfg, err := mirrorConfig(options{nodeNamespace: tc.flag}, "modelwarm-system")
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("--node-namespace=%q: err %v, want one containing %q", tc.flag, err, tc.err)
			}
			continue
		}
		if err != nil || cfg.NodeNamespace != tc.want || cfg.Namespace != "modelwarm-system" {
			t.Errorf("--node-namespace=%q: %+v, %v; want node namespace %q", tc.flag, cfg, err, tc.want)
		}
	}
}

// The chart's 256 MiB limit leaves the collector 10% below it, and a container without a limit sets none.
func TestMemoryLimitFromTheCgroup(t *testing.T) {
	for _, tc := range []struct {
		memoryMax string
		want      int64
		ok        bool
	}{
		{"268435456\n", 241591905, true},
		{"max\n", 0, false},
		{"", 0, false},
	} {
		if got, ok := memoryLimit(tc.memoryMax); got != tc.want || ok != tc.ok {
			t.Errorf("memory.max %q: %d, %v; want %d, %v", tc.memoryMax, got, ok, tc.want, tc.ok)
		}
	}
}
