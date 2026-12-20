package nodecache

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const podKey = "sha256:5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e"

var a10g = &v1alpha1.NodeGPU{Models: []string{"NVIDIA A10G"}, DriverMajor: "570"}

func compileKey(sa string) v1alpha1.CompileKey {
	return v1alpha1.CompileKey{Namespace: "team-a", ServiceAccount: sa, Revision: "hf-a", PodKey: podKey}
}

// tree captures a volume of one file with content into the env's trees, named for key on a node of class node, and
// returns its entry.
func (e *env) tree(content string, key v1alpha1.CompileKey, node *v1alpha1.NodeGPU) v1alpha1.NodeCompileCache {
	e.t.Helper()
	v := e.t.TempDir()
	if err := os.MkdirAll(filepath.Join(v, "triton", "K"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v, "triton", "K", "k.cubin"), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
	root, err := os.Open(v)
	if err != nil {
		e.t.Fatal(err)
	}
	defer root.Close()
	k, err := compilekey.ParseKey(key.PodKey)
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := e.trees.Capture(root, func(d manifest.Digest) string {
		return compilekey.Tree{Namespace: key.Namespace, ServiceAccount: key.ServiceAccount, Revision: key.Revision, Key: k, Node: compilekey.NodeClassOf(node), Manifest: d}.Name()
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return v1alpha1.NodeCompileCache{Name: c.Name, CompileKey: key, ManifestDigest: c.Manifest.String(), Files: int32(c.Files), Bytes: c.Bytes,
		CapturedFrom: v1alpha1.CaptureOrigin{Pod: "vllm-1", At: metav1.NewTime(t0)}}
}

func (e *env) setCompile(captures []v1alpha1.NodeCapture, entries ...v1alpha1.NodeCompileCache) {
	e.t.Helper()
	nc := e.nodeCache()
	nc.Spec.Captures, nc.Spec.CompileCaches = captures, entries
	if err := e.c.Update(e.t.Context(), nc); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) onDisk() []string {
	e.t.Helper()
	trees, err := e.trees.Scan()
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, t := range trees {
		names = append(names, t.Name)
	}
	slices.Sort(names)
	return names
}

func sorted(names ...string) []string { return slices.Sorted(slices.Values(names)) }

// A request is captured once. Its answer goes out in the status and stays the same while the request is in the spec,
// and goes with it.
func TestCaptureRequestIsAnsweredOnce(t *testing.T) {
	e := newEnv(t)
	e.gpu = func() (*v1alpha1.NodeGPU, error) { return a10g, nil }
	var calls []v1alpha1.NodeCapture
	var classes []compilekey.NodeClass
	e.capture = func(c v1alpha1.NodeCapture, n compilekey.NodeClass) v1alpha1.NodeCaptureStatus {
		calls, classes = append(calls, c), append(classes, n)
		return v1alpha1.NodeCaptureStatus{PodUID: c.PodUID, Phase: v1alpha1.CaptureRefused, Message: "refused: triton/x is a symlink"}
	}
	req := v1alpha1.NodeCapture{PodUID: "6f1c2b9e-0d4a-4c8e-9b7a-3e2f1d0c9b8a", CompileKey: compileKey("default")}
	e.setCompile([]v1alpha1.NodeCapture{req})
	e.reconcile()
	e.reconcile()
	want := []v1alpha1.NodeCaptureStatus{{PodUID: req.PodUID, Phase: v1alpha1.CaptureRefused, Message: "refused: triton/x is a symlink"}}
	if got := e.nodeCache().Status.Captures; !slices.Equal(got, want) {
		t.Errorf("status.captures = %+v, want %+v", got, want)
	}
	if len(calls) != 1 || calls[0] != req || !slices.Equal(classes[0].GPUModels, a10g.Models) || classes[0].DriverMajor != "570" {
		t.Errorf("captures = %+v with classes %+v, want the request once with the node's class", calls, classes)
	}

	e.setCompile(nil)
	e.reconcile()
	if got := e.nodeCache().Status.Captures; len(got) != 0 {
		t.Errorf("status.captures after the request left = %+v, want none", got)
	}
}

// A request that arrives while the GPUs do not read is answered Failed, since the tree's name would hold no class.
func TestCaptureFailsWhileTheGPUsDoNotRead(t *testing.T) {
	e := newEnv(t)
	e.gpu = func() (*v1alpha1.NodeGPU, error) { return nil, os.ErrPermission }
	e.capture = func(c v1alpha1.NodeCapture, _ compilekey.NodeClass) v1alpha1.NodeCaptureStatus {
		t.Errorf("captured %s with no node class", c.PodUID)
		return v1alpha1.NodeCaptureStatus{}
	}
	e.setCompile([]v1alpha1.NodeCapture{{PodUID: "6f1c2b9e-0d4a-4c8e-9b7a-3e2f1d0c9b8a", CompileKey: compileKey("default")}})
	e.reconcile()
	if got := e.nodeCache().Status.Captures; len(got) != 1 || got[0].Phase != v1alpha1.CaptureFailed || got[0].Message == "" {
		t.Errorf("status.captures = %+v, want one Failed answer with a message", got)
	}
}

// The agent keeps a tree while an entry names it, or while the request whose answer named it is in the spec. It
// deletes every other tree, and only then.
func TestTreesNoEntryOrRequestNamesAreDeleted(t *testing.T) {
	e := newEnv(t)
	e.gpu = func() (*v1alpha1.NodeGPU, error) { return a10g, nil }
	listed := e.tree("listed", compileKey("default"), a10g)
	fresh := e.tree("fresh", compileKey("default"), a10g)
	stray := e.tree("stray", compileKey("other"), a10g)
	req := v1alpha1.NodeCapture{PodUID: "6f1c2b9e-0d4a-4c8e-9b7a-3e2f1d0c9b8a", CompileKey: compileKey("default")}
	e.capture = func(c v1alpha1.NodeCapture, _ compilekey.NodeClass) v1alpha1.NodeCaptureStatus {
		return v1alpha1.NodeCaptureStatus{PodUID: c.PodUID, Phase: v1alpha1.CaptureDone, NewFiles: 1, Name: fresh.Name,
			ManifestDigest: fresh.ManifestDigest, Files: fresh.Files, Bytes: fresh.Bytes}
	}
	e.setCompile([]v1alpha1.NodeCapture{req}, listed)
	e.reconcile()
	if got, want := e.onDisk(), sorted(listed.Name, fresh.Name); !slices.Equal(got, want) {
		t.Errorf("trees = %v, want the listed one and the one the request's answer names, %v; %s is unlisted", got, want, stray.Name)
	}

	// The controller lists another pod's tree for the same key first, and drops the request.
	e.setCompile(nil, listed)
	e.reconcile()
	if got := e.onDisk(); !slices.Equal(got, []string{listed.Name}) {
		t.Errorf("trees after the request left = %v, want %s alone", got, listed.Name)
	}

	e.setCompile(nil)
	e.reconcile()
	if got := e.onDisk(); len(got) != 0 {
		t.Errorf("trees after the entry left = %v, want none", got)
	}
}

// An entry's tree is Ready while it is on disk with its marker under the name this node computes. A new driver major
// version computes other names, so the tree is Missing. A GPU read that fails says nothing about the tree.
func TestTreeIsMissingAfterANodeClassChange(t *testing.T) {
	e := newEnv(t)
	gpu, gpuErr := a10g, error(nil)
	e.gpu = func() (*v1alpha1.NodeGPU, error) { return gpu, gpuErr }
	entry := e.tree("kernels", compileKey("default"), a10g)
	e.setCompile(nil, entry)
	wantStatus := func(phase v1alpha1.TreePhase, bytes int64) {
		t.Helper()
		e.reconcile()
		want := []v1alpha1.NodeCompileCacheStatus{{Name: entry.Name, Phase: phase, Bytes: bytes}}
		if got := e.nodeCache().Status.CompileCaches; !slices.Equal(got, want) {
			t.Errorf("status.compileCaches = %+v, want %+v", got, want)
		}
	}
	wantStatus(v1alpha1.TreeReady, int64(len("kernels")))

	gpuErr = os.ErrPermission
	wantStatus(v1alpha1.TreeReady, int64(len("kernels")))

	gpu, gpuErr = &v1alpha1.NodeGPU{Models: a10g.Models, DriverMajor: "580"}, nil
	wantStatus(v1alpha1.TreeMissing, 0)

	gpu = a10g
	wantStatus(v1alpha1.TreeReady, int64(len("kernels")))
	if err := e.trees.Discard(entry.Name); err != nil {
		t.Fatal(err)
	}
	wantStatus(v1alpha1.TreeMissing, 0)
}

// An answer goes out at once, even while a fetch holds status writes to one every progressInterval: its pod waits at
// a readiness gate.
func TestDecideWritesANewAnswerAtOnce(t *testing.T) {
	uid := types.UID("6f1c2b9e-0d4a-4c8e-9b7a-3e2f1d0c9b8a")
	o := observed{
		fetches:   map[manifest.RevisionName]fetchState{revName(t, "hf-b"): {running: true}},
		captures:  []v1alpha1.NodeCapture{{PodUID: uid, CompileKey: compileKey("default")}},
		lastWrite: t0,
		now:       t0.Add(time.Second),
	}
	if p := decide(o); p.writeStatus || len(p.capture) != 1 {
		t.Fatalf("before the capture: writeStatus %v, capture %+v; want a capture and no write", p.writeStatus, p.capture)
	}
	o.answers = map[types.UID]v1alpha1.NodeCaptureStatus{uid: {PodUID: uid, Phase: v1alpha1.CaptureFailed, Message: "x"}}
	if p := decide(o); !p.writeStatus || len(p.capture) != 0 {
		t.Errorf("with the answer: writeStatus %v, capture %+v; want the write and no capture", p.writeStatus, p.capture)
	}
}
