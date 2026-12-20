package csi

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

const podKey = "sha256:5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e"

func (e *env) compileTarget(pod, volume string) string {
	return filepath.Join(e.kubelet, "pods", pod, "volumes", "kubernetes.io~csi", volume, "mount")
}

// compileReq is the kubelet's call for the compile cache volume the webhook gives a pod of ns.
func (e *env) compileReq(ns, pod string) *csi.NodePublishVolumeRequest {
	r := e.publishReq("hf-a", ns, pod)
	r.TargetPath = e.compileTarget(pod, "modelwarm-compile-cache")
	r.Readonly = false
	r.VolumeContext["compileKey"] = podKey
	return r
}

func (e *env) scratch(pod string) string { return filepath.Join(e.root, "scratch", pod) }

func (e *env) publish(req *csi.NodePublishVolumeRequest) {
	e.t.Helper()
	if _, err := e.srv.NodePublishVolume(e.t.Context(), req); err != nil {
		e.t.Fatalf("publish %s: %v", req.GetTargetPath(), err)
	}
}

func (e *env) unpublishTarget(target string) {
	e.t.Helper()
	if _, err := e.srv.NodeUnpublishVolume(e.t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: "v", TargetPath: target}); err != nil {
		e.t.Fatalf("unpublish %s: %v", target, err)
	}
}

// wantVolume checks that target holds a compile cache volume, and that the pod's scratch holds the record and a file of
// the cap's size.
func (e *env) wantVolume(pod, target string) {
	e.t.Helper()
	m, ok := e.kernel.table.at(target)
	if !ok || !m.isCompileVolume() {
		e.t.Fatalf("mount at %s = %+v (found %v), want a compile cache volume", target, m, ok)
	}
	b, err := os.ReadFile(filepath.Join(e.scratch(pod), "pod"))
	if err != nil {
		e.t.Fatal(err)
	}
	var got map[string]string
	if err := json.Unmarshal(b, &got); err != nil {
		e.t.Fatal(err)
	}
	want := map[string]string{
		"namespace": "team-a", "name": "vllm-" + pod, "uid": pod, "serviceAccount": "default",
		"revision": "hf-a", "compileKey": podKey, "target": target,
	}
	if !maps.Equal(got, want) {
		e.t.Errorf("record = %v, want %v", got, want)
	}
	fi, err := os.Stat(filepath.Join(e.scratch(pod), "volume.img"))
	if err != nil || fi.Size() != volumeBytes {
		e.t.Errorf("volume file: %v, %v, want %d bytes", fi, err, volumeBytes)
	}
}

func (e *env) wantNoScratch(pod string) {
	e.t.Helper()
	if _, err := os.Stat(e.scratch(pod)); !errors.Is(err, fs.ErrNotExist) {
		e.t.Errorf("scratch of %s: stat err = %v, want not exist", pod, err)
	}
}

func TestCompileVolumePublishAndUnpublishGiveTheSameResultWhenRepeated(t *testing.T) {
	e := newEnv(t)
	target := e.compileTarget("pod-1", "modelwarm-compile-cache")
	for range 2 {
		e.publish(e.compileReq("team-a", "pod-1"))
	}
	e.wantVolume("pod-1", target)
	if e.kernel.volumes != 1 {
		t.Errorf("%d volumes after a repeated publish, want 1", e.kernel.volumes)
	}
	if n := e.inUse()[e.rev]; n != 0 {
		t.Errorf("inUse of hf-a = %d, want 0: a compile cache volume does not mount the revision", n)
	}
	if len(e.warmer.calls) != 0 {
		t.Errorf("warmer calls = %+v, want none", e.warmer.calls)
	}

	for range 2 {
		e.unpublishTarget(target)
	}
	if _, ok := e.kernel.table.at(target); ok {
		t.Error("target still mounted after unpublish")
	}
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("target after unpublish: stat err = %v, want not exist", err)
	}
	e.wantNoScratch("pod-1")
}

func TestCompileVolumeRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  func(e *env) *csi.NodePublishVolumeRequest
		off  bool
		code codes.Code
	}{
		{"namespace authorized but not opted in", func(e *env) *csi.NodePublishVolumeRequest { return e.compileReq("team-c", "p") }, false, codes.PermissionDenied},
		{"namespace not authorized", func(e *env) *csi.NodePublishVolumeRequest { return e.compileReq("team-b", "p") }, false, codes.PermissionDenied},
		{"revision not on the node", func(e *env) *csi.NodePublishVolumeRequest {
			r := e.compileReq("team-a", "p")
			r.VolumeContext[attrRevision] = "hf-c"
			return r
		}, false, codes.PermissionDenied},
		{"no service account", func(e *env) *csi.NodePublishVolumeRequest {
			r := e.compileReq("team-a", "p")
			delete(r.VolumeContext, attrServiceAccount)
			return r
		}, false, codes.PermissionDenied},
		{"no key", func(e *env) *csi.NodePublishVolumeRequest {
			r := e.compileReq("team-a", "p")
			delete(r.VolumeContext, "compileKey")
			return r
		}, false, codes.InvalidArgument},
		{"bad key", func(e *env) *csi.NodePublishVolumeRequest {
			r := e.compileReq("team-a", "p")
			r.VolumeContext["compileKey"] = "sha256:../x"
			return r
		}, false, codes.InvalidArgument},
		{"compile cache off", func(e *env) *csi.NodePublishVolumeRequest { return e.compileReq("team-a", "p") }, true, codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.off {
				e.srv.cfg.CompileVolumeBytes = 0
			}
			_, err := e.srv.NodePublishVolume(t.Context(), tc.req(e))
			if got := status.Code(err); got != tc.code {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.code)
			}
			if e.kernel.volumes != 0 {
				t.Errorf("refused publish made %d volumes", e.kernel.volumes)
			}
			e.wantNoScratch("p")
		})
	}
}

// The kubelet repeats a publish after a timeout and after an agent restart, and the engine may be writing by then. A
// pod that has its volume keeps it, even once its namespace has opted out.
func TestCompileVolumeRepeatedPublishAfterAnOptOutChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.publish(e.compileReq("team-a", "pod-1"))
	var nc v1alpha1.NodeCache
	if err := e.nodes.Get(t.Context(), client.ObjectKey{Name: node}, &nc); err != nil {
		t.Fatal(err)
	}
	nc.Spec.Revisions[0].CompileNamespaces = nil
	if err := e.nodes.Update(t.Context(), &nc); err != nil {
		t.Fatal(err)
	}
	e.publish(e.compileReq("team-a", "pod-1"))
	if e.kernel.volumes != 1 {
		t.Errorf("%d volumes, want 1", e.kernel.volumes)
	}
	e.wantVolume("pod-1", e.compileTarget("pod-1", "modelwarm-compile-cache"))

	_, err := e.srv.NodePublishVolume(t.Context(), e.compileReq("team-a", "pod-2"))
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("a new pod after the opt-out: err = %v, want PermissionDenied", err)
	}
}

// The scratch is the pod's, so a second compile cache volume in one pod is refused and leaves the first alone.
func TestSecondCompileVolumeOfAPodIsRefused(t *testing.T) {
	e := newEnv(t)
	first := e.compileTarget("pod-1", "modelwarm-compile-cache")
	e.publish(e.compileReq("team-a", "pod-1"))
	second := e.compileReq("team-a", "pod-1")
	second.TargetPath = e.compileTarget("pod-1", "by-hand")
	if _, err := e.srv.NodePublishVolume(t.Context(), second); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("second volume: err = %v, want AlreadyExists", err)
	}
	e.wantVolume("pod-1", first)
}

// An unpublish names only a target, so one of the pod's model volume must not take its compile cache volume's scratch.
func TestUnpublishOfAModelVolumeKeepsTheCompileVolume(t *testing.T) {
	e := newEnv(t)
	e.publish(e.publishReq("hf-a", "team-a", "pod-1"))
	e.publish(e.compileReq("team-a", "pod-1"))
	e.unpublish("pod-1")
	e.wantVolume("pod-1", e.compileTarget("pod-1", "modelwarm-compile-cache"))
}

func TestFailedCompileVolumeLeavesNothing(t *testing.T) {
	e := newEnv(t)
	e.kernel.failVolume = errors.New("mke2fs: exit status 1")
	if _, err := e.srv.NodePublishVolume(t.Context(), e.compileReq("team-a", "pod-1")); status.Code(err) != codes.Internal {
		t.Fatalf("err = %v, want Internal", err)
	}
	e.wantNoScratch("pod-1")

	e.kernel.failVolume = nil
	e.publish(e.compileReq("team-a", "pod-1"))
	e.wantVolume("pod-1", e.compileTarget("pod-1", "modelwarm-compile-cache"))
}

// A crash between writing the scratch and mounting leaves files no engine wrote to. The next publish starts over.
func TestCompileVolumePublishStartsOverFromWhatACrashLeft(t *testing.T) {
	e := newEnv(t)
	dir := e.scratch("pod-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"pod": `{"target":"`, "volume.img": "half a filesystem", "stray": "x"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e.publish(e.compileReq("team-a", "pod-1"))
	e.wantVolume("pod-1", e.compileTarget("pod-1", "modelwarm-compile-cache"))
	if _, err := os.Stat(filepath.Join(dir, "stray")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a leftover file survived the publish: stat err = %v", err)
	}
}

// After a restart the agent keeps the volumes pods mount, removes the scratch of every other, and can still unpublish
// a volume the agent before it published.
func TestRestartKeepsMountedVolumesAndRemovesTheRest(t *testing.T) {
	e := newEnv(t)
	mounted := e.compileTarget("pod-1", "modelwarm-compile-cache")
	e.publish(e.compileReq("team-a", "pod-1"))
	// pod-2's unpublish unmounted it and the agent stopped before it removed the scratch. pod-3's publish stopped
	// before it wrote the record.
	e.publish(e.compileReq("team-a", "pod-2"))
	if err := e.kernel.Unmount(e.compileTarget("pod-2", "modelwarm-compile-cache")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.scratch("pod-3"), 0o700); err != nil {
		t.Fatal(err)
	}

	e.srv = e.newServer()
	if err := e.srv.sweepScratch(); err != nil {
		t.Fatal(err)
	}
	e.wantVolume("pod-1", mounted)
	e.wantNoScratch("pod-2")
	e.wantNoScratch("pod-3")

	e.publish(e.compileReq("team-a", "pod-1"))
	if e.kernel.volumes != 2 {
		t.Errorf("%d volumes after a publish repeated by the new agent, want 2", e.kernel.volumes)
	}
	e.unpublishTarget(mounted)
	e.wantNoScratch("pod-1")
}

// The pod may be gone when the kubelet has given up, and a volume made for it would never be unmounted.
func TestAbandonedCompileVolumePublishMakesNothing(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.srv.NodePublishVolume(ctx, e.compileReq("team-a", "pod-1")); status.Code(err) != codes.Canceled {
		t.Fatalf("err = %v, want Canceled", err)
	}
	if e.kernel.volumes != 0 {
		t.Errorf("%d volumes, want 0", e.kernel.volumes)
	}
	e.wantNoScratch("pod-1")
}
