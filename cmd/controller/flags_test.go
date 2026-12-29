package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/mirror"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
)

// mirrorOptions are the mirror flags as the chart passes them for a bucket.
func mirrorOptions(selector, tolerations string) options {
	return options{
		mirrorBucket: "example-mirror", mirrorPrefix: "modelwarm", mirrorImage: "registry.example/controller:v1",
		mirrorSA: "modelwarm-mirror", hfEndpoint: "https://huggingface.co",
		mirrorNodeSelector: selector, mirrorTolerations: tolerations,
	}
}

// The chart passes the mirror Jobs' node selector and tolerations as JSON, and "{}" and "[]" when none are set.
func TestMirrorFlagsAsTheChartPassesThem(t *testing.T) {
	cfg, err := mirrorConfig(mirrorOptions(`{"kubernetes.io/os":"linux"}`,
		`[{"key":"dedicated","operator":"Equal","value":"system","effect":"NoSchedule"}]`), "modelwarm-system")
	if err != nil {
		t.Fatal(err)
	}
	want := mirror.Config{
		Location:  s3.Location{Bucket: "example-mirror", Prefix: "modelwarm"},
		Namespace: "modelwarm-system", NodeNamespace: "modelwarm-system-node",
		Image: "registry.example/controller:v1", ServiceAccount: "modelwarm-mirror", HFEndpoint: "https://huggingface.co",
		NodeSelector: map[string]string{"kubernetes.io/os": "linux"},
		Tolerations:  []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "system", Effect: corev1.TaintEffectNoSchedule}},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("config = %+v\nwant     %+v", cfg, want)
	}
	if !cfg.Mirroring() {
		t.Error("a bucket does not turn mirroring on")
	}

	for _, empty := range [][2]string{{"{}", "[]"}, {"null", "null"}, {"", ""}} {
		cfg, err := mirrorConfig(mirrorOptions(empty[0], empty[1]), "modelwarm-system")
		if err != nil || len(cfg.NodeSelector) != 0 || len(cfg.Tolerations) != 0 || !cfg.Mirroring() {
			t.Errorf("selector %q, tolerations %q: %+v, %v; want mirroring with neither", empty[0], empty[1], cfg, err)
		}
	}
}

func TestMirrorFlagsTheControllerRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, err string
		change    func(o *options)
	}{
		{"bucket without an image", "--mirror-image", func(o *options) { o.mirrorImage = "" }},
		{"bucket with a slash", "bucket", func(o *options) { o.mirrorBucket = "example-mirror/modelwarm" }},
		{"node selector that is not an object", "--mirror-node-selector", func(o *options) { o.mirrorNodeSelector = "kubernetes.io/os=linux" }},
		{"tolerations that are not a list", "--mirror-tolerations", func(o *options) { o.mirrorTolerations = `{"key":"dedicated"}` }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := mirrorOptions("{}", "[]")
			tc.change(&o)
			if cfg, err := mirrorConfig(o, "modelwarm-system"); err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("mirrorConfig = %+v, %v; want an error naming %s", cfg, err, tc.err)
			}
		})
	}
}

// Without a bucket nodes fetch from the origin, and the mirror flags the chart then leaves out change nothing.
func TestNoBucketTurnsMirroringOff(t *testing.T) {
	o := mirrorOptions("not json", "not json")
	o.mirrorBucket, o.mirrorImage = "", ""
	cfg, err := mirrorConfig(o, "modelwarm-system")
	if err != nil || cfg.Mirroring() {
		t.Errorf("mirrorConfig = %+v, %v; want mirroring off", cfg, err)
	}
}

// Placement leaves --disk-reserve-percent of each store free, so a value outside 0 to 100 stops the controller before
// it places anything.
func TestDiskReserveOutsideAPercentIsRefused(t *testing.T) {
	for _, p := range []int{-1, 101} {
		if err := run(options{diskReservePercent: p}); err == nil || !strings.Contains(err.Error(), "--disk-reserve-percent") {
			t.Errorf("--disk-reserve-percent=%d: err %v, want one naming the flag", p, err)
		}
	}
	// The namespaces clash, so run stops at the mirror flags, past the reserve's check and before any cluster.
	for _, p := range []int{0, 100} {
		err := run(options{diskReservePercent: p, namespace: "modelwarm-system", nodeNamespace: "modelwarm-system"})
		if err == nil || strings.Contains(err.Error(), "--disk-reserve-percent") {
			t.Errorf("--disk-reserve-percent=%d: err %v, want one that is not about the reserve", p, err)
		}
	}
}

func TestPlacementWritesBelowOneIsRefused(t *testing.T) {
	if err := run(options{captureTimeout: time.Minute}); err == nil || !strings.Contains(err.Error(), "--placement-writes") {
		t.Errorf("--placement-writes=0: err %v, want one naming the flag", err)
	}
}
