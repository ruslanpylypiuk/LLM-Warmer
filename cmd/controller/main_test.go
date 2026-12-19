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
