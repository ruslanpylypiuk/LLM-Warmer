package main

import (
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/warm"
)

func parse(t *testing.T, env map[string]string, args ...string) options {
	t.Helper()
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	o, err := parseFlags(fs, args, func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("parse %q: %v", args, err)
	}
	return o
}

// The chart passes the node's name only through $NODE_NAME, and the rest as flags.
func TestFlagsAsTheChartPassesThem(t *testing.T) {
	o := parse(t, map[string]string{"NODE_NAME": "gpu-node-1"},
		"--store-dir=/var/lib/modelwarm", "--workers=32", "--csi-socket=/csi/csi.sock", "--kubelet-dir=/var/lib/kubelet",
		"--hf-endpoint=https://hf-proxy.example", "--warm-image=registry.example/agent:v1", "--store-host-dir=/var/lib/modelwarm",
		"--namespace=modelwarm-system-node", "--compile-volume-bytes=21474836480", "--disk-floor-percent=10",
		"--image-pull-deadline=10m")
	want := options{
		healthAddr: ":8081", metricsAddr: ":8080", storeDir: "/var/lib/modelwarm", nodeName: "gpu-node-1",
		csiSocket: "/csi/csi.sock", kubeletDir: "/var/lib/kubelet", workers: 32, warmImage: "registry.example/agent:v1",
		storeHostDir: "/var/lib/modelwarm", namespace: "modelwarm-system-node", hfEndpoint: "https://hf-proxy.example",
		compileVolumeBytes: 20 << 30, diskFloorPercent: 10, pullDeadline: 10 * time.Minute,
	}
	if o != want {
		t.Errorf("options = %+v\nwant      %+v", o, want)
	}
	if err := o.validate(); err != nil {
		t.Errorf("validate: %v", err)
	}
}

// Without flags the agent warms nothing and refuses every compile cache volume: both start only when asked for.
func TestDefaultsTurnOptionalFeaturesOff(t *testing.T) {
	o := parse(t, map[string]string{"NODE_NAME": "gpu-node-1"})
	if o.warmImage != "" || o.compileVolumeBytes != 0 {
		t.Errorf("warm image %q, compile volume bytes %d; want both off", o.warmImage, o.compileVolumeBytes)
	}
	if o.pullDeadline != 15*time.Minute {
		t.Errorf("image pull deadline %v, want the record's 15m", o.pullDeadline)
	}
	if err := o.validate(); err != nil {
		t.Errorf("validate the defaults: %v", err)
	}
	if o := parse(t, map[string]string{"NODE_NAME": "gpu-node-1"}, "--node-name=gpu-node-2"); o.nodeName != "gpu-node-2" {
		t.Errorf("--node-name over $NODE_NAME: node name %q, want gpu-node-2", o.nodeName)
	}
}

func TestOptionsTheAgentRefuses(t *testing.T) {
	valid := func() options {
		return parse(t, map[string]string{"NODE_NAME": "gpu-node-1"}, "--warm-image=registry.example/agent:v1",
			"--store-host-dir=/var/lib/modelwarm", "--namespace=modelwarm-system-node")
	}
	for _, tc := range []struct {
		name   string
		change func(o *options)
		ok     bool
	}{
		{"no node name", func(o *options) { o.nodeName = "" }, false},
		{"no workers", func(o *options) { o.workers = 0 }, false},
		{"one worker", func(o *options) { o.workers = 1 }, true},
		{"warm image without host store dir", func(o *options) { o.storeHostDir = "" }, false},
		{"warm image without namespace", func(o *options) { o.namespace = "" }, false},
		{"no warm image, no host store dir or namespace", func(o *options) { o.warmImage, o.storeHostDir, o.namespace = "", "", "" }, true},
		{"compile volume given in MiB", func(o *options) { o.compileVolumeBytes = 20480 }, false},
		{"compile volume one byte under the minimum", func(o *options) { o.compileVolumeBytes = 16<<20 - 1 }, false},
		{"compile volume at the minimum", func(o *options) { o.compileVolumeBytes = 16 << 20 }, true},
		{"negative compile volume", func(o *options) { o.compileVolumeBytes = -1 }, false},
		{"no pull deadline", func(o *options) { o.pullDeadline = 0 }, false},
		{"negative pull deadline", func(o *options) { o.pullDeadline = -time.Second }, false},
		{"pull deadline under a second", func(o *options) { o.pullDeadline = 999 * time.Millisecond }, false},
		{"one second pull deadline", func(o *options) { o.pullDeadline = time.Second }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := valid()
			tc.change(&o)
			if err := o.validate(); (err == nil) != tc.ok {
				t.Errorf("validate = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

// A reader pod runs "agent warm" with the args the warm package gives it, and the agent reads the result from the
// container's termination log.
func TestWarmWritesWhatItRead(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{"config.json": `{"a":1}`, "model-00001-of-00002.safetensors": strings.Repeat("w", 3000), "sub/tokenizer.json": "{}"}
	var total int64
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		total += int64(len(body))
	}
	result := filepath.Join(t.TempDir(), "termination-log")

	if err := warmMain([]string{"--dir=" + dir, "--result-file=" + result}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(result)
	if err != nil {
		t.Fatal(err)
	}
	var res warm.Result
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatalf("result %q: %v", b, err)
	}
	if res.Bytes != total || res.Seconds <= 0 {
		t.Errorf("result = %+v, want %d bytes in more than 0 seconds", res, total)
	}
}

// A read that fails must fail the reader, and write no result the agent would report as a warm.
func TestWarmFailureWritesNoResult(t *testing.T) {
	result := filepath.Join(t.TempDir(), "termination-log")
	for _, args := range [][]string{
		{"--dir=" + filepath.Join(t.TempDir(), "missing"), "--result-file=" + result},
		{"--result-file=" + result},
	} {
		if err := warmMain(args); err == nil {
			t.Errorf("warm %q: no error", args)
		}
		if _, err := os.Stat(result); !os.IsNotExist(err) {
			t.Errorf("warm %q: result file stat err = %v, want not exist", args, err)
		}
	}
}

// A pull reader runs "agent warm" with warm.PullArgs: it opens the image volume's root and reads nothing.
func TestWarmImageOpensTheVolume(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if args := warm.PullArgs; len(args) != 2 || args[0] != "warm" || !strings.HasPrefix(args[1], "--image=") {
		t.Fatalf("warm.PullArgs = %q, want warm --image=<dir>", args)
	}
	if err := warmMain([]string{"--image=" + root}); err != nil {
		t.Errorf("warm --image on a directory: %v", err)
	}
	// An image whose root its user may not read, such as one with a root of mode 0700 owned by root.
	closed := filepath.Join(root, "closed")
	if err := os.Mkdir(closed, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	if err := warmMain([]string{"--image=" + closed}); err != nil {
		t.Errorf("warm --image on a directory its user may not read: %v", err)
	}
	for _, args := range [][]string{
		{"--image=" + filepath.Join(root, "missing")},
		{"--image=" + filepath.Join(root, "file")},
		{"--image=" + root, "--dir=" + root},
	} {
		if err := warmMain(args); err == nil {
			t.Errorf("warm %q: no error", args)
		}
	}
}
