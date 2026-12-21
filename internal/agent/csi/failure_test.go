package csi

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// A read-only publish that finds the target already mounted succeeds only when that mount is the read-only bind of the
// revision. Anything else there, such as a writable view of the store, would be handed to the pod as if it were.
func TestPublishRefusesATargetThatHoldsAnotherMount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mount func(e *env, target string) mountEntry
	}{
		{"writable bind of the revision", func(e *env, target string) mountEntry {
			dir, err := e.st.Path(e.rev)
			if err != nil {
				t.Fatal(err)
			}
			dev, root, _ := e.kernel.table.locate(dir)
			return mountEntry{dev: dev, root: root, mountPoint: target, source: disk}
		}},
		{"compile cache volume", func(e *env, target string) mountEntry {
			return mountEntry{dev: "7:9", root: "/", mountPoint: target, source: "/dev/loop9"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			target := e.target("pod-1")
			there := tc.mount(e, target)
			e.kernel.table = append(e.kernel.table, there)

			_, err := e.srv.NodePublishVolume(t.Context(), e.publishReq("hf-a", "team-a", "pod-1"))
			if status.Code(err) != codes.AlreadyExists {
				t.Fatalf("err = %v, want AlreadyExists", err)
			}
			if m, _ := e.kernel.table.at(target); m != there || e.kernel.binds != 0 {
				t.Errorf("mount at target = %+v after %d binds, want %+v untouched", m, e.kernel.binds, there)
			}
			if len(e.warmer.calls) != 0 || e.notified != 0 {
				t.Errorf("%d warm calls and %d notifications for a refused publish", len(e.warmer.calls), e.notified)
			}
		})
	}
}

// The agent removes a revision only when InUse says no pod mounts it, so InUse must fail when it cannot count, never
// report a count that leaves some pods out.
func TestInUseFailsWhenItCannotCount(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(e *env)
	}{
		{"mount table unreadable", func(e *env) { e.kernel.failMountInfo = errors.New("read /proc/self/mountinfo: EIO") }},
		{"readers unknown", func(e *env) { e.warmer.readersErr = errors.New("pod cache not synced") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := e.srv.NodePublishVolume(t.Context(), e.publishReq("hf-a", "team-a", "pod-1")); err != nil {
				t.Fatal(err)
			}
			tc.fail(e)
			if n, err := e.srv.InUse(); err == nil {
				t.Errorf("InUse = %v, nil; want an error", n)
			}
		})
	}
}

// The kubelet passes targets under its pods dir. Any other path, even one that is mounted, must be left alone.
func TestUnpublishLeavesPathsOutsideThePodsDirAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target func(e *env) string
		volID  string
	}{
		{"outside the pods dir", func(e *env) string { return filepath.Join(e.kubelet, "plugins", "x") }, "v"},
		{"the pods dir itself", func(e *env) string { return filepath.Join(e.kubelet, "pods") }, "v"},
		{"climbs out of the pods dir", func(e *env) string { return e.kubelet + "/pods/pod-1/../../plugins/x" }, "v"},
		{"no volume id", func(e *env) string { return e.target("pod-1") }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			target := tc.target(e)
			if err := os.MkdirAll(target, 0o750); err != nil {
				t.Fatal(err)
			}
			there := mountEntry{dev: "259:1", root: "/data", mountPoint: filepath.Clean(target), source: disk}
			e.kernel.table = append(e.kernel.table, there)

			_, err := e.srv.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: tc.volID, TargetPath: target})
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("err = %v, want InvalidArgument", err)
			}
			if _, ok := e.kernel.table.at(there.mountPoint); !ok {
				t.Error("the mount was unmounted")
			}
			if _, err := os.Stat(target); err != nil {
				t.Errorf("the directory is gone: %v", err)
			}
			if e.notified != 0 {
				t.Errorf("notified %d times for a refused unpublish", e.notified)
			}
		})
	}
}

// An unmount that fails must fail the call and keep what the volume needs, so the kubelet's retry finishes the job.
func TestUnpublishThatCannotUnmountFailsAndCanBeRetried(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target func(e *env) string
		req    func(e *env) *csi.NodePublishVolumeRequest
	}{
		{"model volume", func(e *env) string { return e.target("pod-1") }, func(e *env) *csi.NodePublishVolumeRequest {
			return e.publishReq("hf-a", "team-a", "pod-1")
		}},
		{"compile cache volume", func(e *env) string { return e.compileTarget("pod-1", "modelwarm-compile-cache") }, func(e *env) *csi.NodePublishVolumeRequest {
			return e.compileReq("team-a", "pod-1")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			target := tc.target(e)
			e.publish(tc.req(e))
			notified := e.notified
			_, hadScratch := os.Stat(e.scratch("pod-1"))

			e.kernel.failUnmount = errors.New("unmount: device or resource busy")
			_, err := e.srv.NodeUnpublishVolume(t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: "v", TargetPath: target})
			if status.Code(err) != codes.Internal {
				t.Fatalf("err = %v, want Internal", err)
			}
			if _, ok := e.kernel.table.at(target); !ok {
				t.Fatal("target not mounted after a failed unmount")
			}
			if _, err := os.Stat(target); err != nil {
				t.Errorf("target removed after a failed unmount: %v", err)
			}
			if _, err := os.Stat(e.scratch("pod-1")); (err == nil) != (hadScratch == nil) {
				t.Errorf("scratch after a failed unmount: stat err = %v, before it %v", err, hadScratch)
			}
			if e.notified != notified {
				t.Errorf("notified for a failed unpublish")
			}

			e.kernel.failUnmount = nil
			e.unpublishTarget(target)
			if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("target after the retry: stat err = %v, want not exist", err)
			}
			e.wantNoScratch("pod-1")
		})
	}
}

// A NodeCache that cannot be read says nothing about access: the publish fails with a code the kubelet retries, and
// mounts nothing. A NodeCache that does not exist denies every namespace.
func TestPublishWithoutTheNodeCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code codes.Code
	}{
		{"API unreachable", errors.New("dial tcp: connection refused"), codes.Unavailable},
		{"NodeCache missing", apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "nodecaches"}, node), codes.PermissionDenied},
	} {
		for _, req := range []struct {
			name string
			req  func(e *env) *csi.NodePublishVolumeRequest
		}{
			{"model volume", func(e *env) *csi.NodePublishVolumeRequest { return e.publishReq("hf-a", "team-a", "pod-1") }},
			{"compile cache volume", func(e *env) *csi.NodePublishVolumeRequest { return e.compileReq("team-a", "pod-1") }},
		} {
			t.Run(tc.name+"/"+req.name, func(t *testing.T) {
				e := newEnv(t)
				e.srv.nodes = interceptor.NewClient(e.nodes.(client.WithWatch), interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return tc.err
					},
				})
				_, err := e.srv.NodePublishVolume(t.Context(), req.req(e))
				if status.Code(err) != tc.code {
					t.Fatalf("err = %v, want %v", err, tc.code)
				}
				if e.kernel.binds != 0 || e.kernel.volumes != 0 || len(e.warmer.calls) != 0 {
					t.Errorf("%d binds, %d volumes and %d warm calls", e.kernel.binds, e.kernel.volumes, len(e.warmer.calls))
				}
				e.wantNoScratch("pod-1")
			})
		}
	}
}
