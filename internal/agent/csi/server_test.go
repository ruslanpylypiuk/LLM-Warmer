package csi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/go-logr/logr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/compile"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/dir"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

const node = "gpu-node-1"

// fakeKernel keeps a mount table and serves it as mountinfo, as the kernel would after each call.
type fakeKernel struct {
	table   mountTable
	binds   int
	volumes int
	// failVolume, when set, is what MountNewVolume returns.
	failVolume error
	// failUnmount and failMountInfo, when set, are what Unmount and MountInfo return.
	failUnmount, failMountInfo error
}

const disk = "/dev/nvme0n1p1"

func newFakeKernel() *fakeKernel {
	return &fakeKernel{table: mountTable{{dev: "259:1", root: "/", mountPoint: "/", source: disk}}}
}

func (k *fakeKernel) BindReadOnly(source, target string) error {
	dev, root, ok := k.table.locate(source)
	if !ok {
		return fmt.Errorf("no filesystem holds %s", source)
	}
	k.binds++
	k.table = append(k.table, mountEntry{dev: dev, root: root, mountPoint: target, readOnly: true, source: disk})
	return nil
}

// MountNewVolume uses target itself as the new filesystem, which fill writes before it counts as mounted.
func (k *fakeKernel) MountNewVolume(image, target string, fill func(*os.File) error) error {
	if k.failVolume != nil {
		return k.failVolume
	}
	if _, err := os.Stat(image); err != nil {
		return err
	}
	root, err := os.Open(target)
	if err != nil {
		return err
	}
	err = fill(root)
	root.Close()
	if err != nil {
		// The real filesystem goes with its descriptor.
		return errors.Join(err, emptyDir(target))
	}
	k.volumes++
	k.table = append(k.table, mountEntry{dev: fmt.Sprintf("7:%d", k.volumes), root: "/", mountPoint: target, source: fmt.Sprintf("/dev/loop%d", k.volumes)})
	return nil
}

// Unmount leaves the empty directory that was under a compile cache volume.
func (k *fakeKernel) Unmount(target string) error {
	if k.failUnmount != nil {
		return k.failUnmount
	}
	for i := len(k.table) - 1; i >= 0; i-- {
		if k.table[i].mountPoint == target {
			if k.table[i].isCompileVolume() {
				if err := emptyDir(target); err != nil {
					return err
				}
			}
			k.table = append(k.table[:i], k.table[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("unmount %s: not mounted", target)
}

func emptyDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Mkdir(dir, 0o750)
}

func (k *fakeKernel) MountInfo() ([]byte, error) {
	if k.failMountInfo != nil {
		return nil, k.failMountInfo
	}
	var b strings.Builder
	for i, e := range k.table {
		opts := "rw,relatime"
		if e.readOnly {
			opts = "ro,nosuid,nodev,relatime"
		}
		fmt.Fprintf(&b, "%d 1 %s %s %s %s shared:1 - ext4 %s rw\n", i+1, e.dev, e.root, e.mountPoint, opts, e.source)
	}
	return []byte(b.String()), nil
}

type warmCall struct {
	rev manifest.RevisionName
	pod PodInfo
}

type recordingWarmer struct {
	calls      []warmCall
	readers    map[manifest.RevisionName]int32
	readersErr error
}

func (w *recordingWarmer) OnPublish(_ context.Context, rev manifest.RevisionName, pod PodInfo) {
	w.calls = append(w.calls, warmCall{rev, pod})
}

func (w *recordingWarmer) Readers() (map[manifest.RevisionName]int32, error) {
	return w.readers, w.readersErr
}

type env struct {
	t        *testing.T
	root     string
	st       *store.Store
	kernel   *fakeKernel
	warmer   *recordingWarmer
	notified int
	srv      *Server
	nodes    client.Client
	kubelet  string
	rev      manifest.RevisionName
	trees    *compile.Store
	// gpu and gpuErr are what the node's GPU read gives.
	gpu    *v1alpha1.NodeGPU
	gpuErr error
}

// volumeBytes is the size of the compile cache volumes in the tests.
const volumeBytes = 64 << 20

// newEnv has a store holding the complete revision "hf-a" and the incomplete "hf-b", both in the NodeCache spec with
// team-a authorized. team-a opted in to the compile cache of hf-a, and team-c may use hf-a and did not opt in. The
// ModelRevisions authorize the same namespaces, and hf-c, which is not placed on the node, team-a.
func newEnv(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "config.json"), []byte(`{"a":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h := manifest.GitSHA1.NewHasher(7)
	h.Write([]byte(`{"a":1}`))
	f, err := manifest.NewFile("config.json", 7, h.Digest())
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.New([]manifest.File{f})
	if err != nil {
		t.Fatal(err)
	}
	trees, err := compile.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, root: root, st: st, kernel: newFakeKernel(), warmer: &recordingWarmer{}, kubelet: filepath.Join(t.TempDir(), "kubelet"),
		trees: trees, gpu: &v1alpha1.NodeGPU{Models: []string{"NVIDIA A10G"}, DriverMajor: "570"}}
	e.rev, _ = manifest.ParseRevisionName("hf-a")
	if err := st.Ensure(t.Context(), e.rev, m, dir.New(src), store.EnsureOptions{Workers: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "revisions", "hf-b"), 0o755); err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	nc := &v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: node}, Spec: v1alpha1.NodeCacheSpec{Revisions: []v1alpha1.NodeRevision{
		{Name: "hf-a", AuthorizedNamespaces: []string{"team-a", "team-c"}, CompileNamespaces: []string{"team-a"}},
		{Name: "hf-b", AuthorizedNamespaces: []string{"team-a"}},
	}}}
	revs := []client.Object{nc}
	for name, nss := range map[string][]string{"hf-a": {"team-a", "team-c"}, "hf-b": {"team-a"}, "hf-c": {"team-a"}} {
		revs = append(revs, &v1alpha1.ModelRevision{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1alpha1.ModelRevisionStatus{AuthorizedNamespaces: nss}})
	}
	e.nodes = fake.NewClientBuilder().WithScheme(scheme).WithObjects(revs...).Build()
	e.srv = e.newServer()
	return e
}

// newServer is a Server over the env's store, kernel and NodeCache: a second one is the agent after a restart.
func (e *env) newServer() *Server {
	return New(e.st, e.nodes, e.nodes, e.kernel, e.warmer, func() { e.notified++ },
		Config{NodeName: node, StoreDir: e.root, KubeletDir: e.kubelet, CompileVolumeBytes: volumeBytes, Trees: e.trees,
			GPU: func() (*v1alpha1.NodeGPU, error) { return e.gpu, e.gpuErr }, Version: "test"}, logr.Discard())
}

func (e *env) target(pod string) string {
	return filepath.Join(e.kubelet, "pods", pod, "volumes", "kubernetes.io~csi", "model", "mount")
}

func (e *env) publishReq(rev, ns, pod string) *csi.NodePublishVolumeRequest {
	return &csi.NodePublishVolumeRequest{
		VolumeId:         "csi-" + pod,
		TargetPath:       e.target(pod),
		VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
		Readonly:         true,
		VolumeContext: map[string]string{
			attrRevision: rev, attrPodNamespace: ns, attrPodName: "vllm-" + pod, attrPodUID: pod,
			attrServiceAccount: "default", "csi.storage.k8s.io/ephemeral": "true",
		},
	}
}

func (e *env) unpublish(pod string) {
	e.t.Helper()
	if _, err := e.srv.NodeUnpublishVolume(e.t.Context(), &csi.NodeUnpublishVolumeRequest{VolumeId: "csi-" + pod, TargetPath: e.target(pod)}); err != nil {
		e.t.Fatalf("unpublish %s: %v", pod, err)
	}
}

func (e *env) inUse() map[manifest.RevisionName]int32 {
	e.t.Helper()
	n, err := e.srv.InUse()
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestPublishBindsTheRevisionReadOnlyOnceAndUnpublishUndoesIt(t *testing.T) {
	e := newEnv(t)
	revDir, err := e.st.Path(e.rev)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := e.srv.NodePublishVolume(t.Context(), e.publishReq("hf-a", "team-a", "pod-1")); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	m, ok := e.kernel.table.at(e.target("pod-1"))
	if !ok || m.root != revDir || !m.readOnly {
		t.Fatalf("mount at target = %+v (found %v), want a read-only bind of %s", m, ok, revDir)
	}
	if e.kernel.binds != 1 {
		t.Errorf("%d binds after a repeated publish, want 1", e.kernel.binds)
	}
	if got := e.inUse()[e.rev]; got != 1 {
		t.Errorf("inUse = %d, want 1", got)
	}
	want := warmCall{e.rev, PodInfo{Namespace: "team-a", Name: "vllm-pod-1", UID: "pod-1", ServiceAccount: "default"}}
	if len(e.warmer.calls) != 2 || e.warmer.calls[0] != want {
		t.Errorf("warmer calls = %+v, want %+v twice", e.warmer.calls, want)
	}

	if _, err := e.srv.NodePublishVolume(t.Context(), e.publishReq("hf-a", "team-a", "pod-2")); err != nil {
		t.Fatalf("publish to a second pod: %v", err)
	}
	if got := e.inUse()[e.rev]; got != 2 {
		t.Errorf("inUse with two pods = %d, want 2", got)
	}

	for range 2 {
		e.unpublish("pod-1")
	}
	if _, ok := e.kernel.table.at(e.target("pod-1")); ok {
		t.Error("target still mounted after unpublish")
	}
	if _, err := os.Stat(e.target("pod-1")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("target after unpublish: stat err = %v, want not exist", err)
	}
	if got := e.inUse()[e.rev]; got != 1 {
		t.Errorf("inUse after one unpublish = %d, want 1", got)
	}
	if e.notified != 5 {
		t.Errorf("notified %d times, want once per publish and unpublish call (5)", e.notified)
	}
}

func TestPublishRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  func(e *env) *csi.NodePublishVolumeRequest
		code codes.Code
	}{
		{"incomplete revision", func(e *env) *csi.NodePublishVolumeRequest { return e.publishReq("hf-b", "team-a", "p") }, codes.FailedPrecondition},
		{"revision not placed on the node", func(e *env) *csi.NodePublishVolumeRequest { return e.publishReq("hf-c", "team-a", "p") }, codes.FailedPrecondition},
		{"revision unknown", func(e *env) *csi.NodePublishVolumeRequest { return e.publishReq("hf-x", "team-a", "p") }, codes.PermissionDenied},
		{"namespace not authorized", func(e *env) *csi.NodePublishVolumeRequest { return e.publishReq("hf-a", "team-b", "p") }, codes.PermissionDenied},
		{"no pod namespace", func(e *env) *csi.NodePublishVolumeRequest { return e.publishReq("hf-a", "", "p") }, codes.PermissionDenied},
		{"read-write request", func(e *env) *csi.NodePublishVolumeRequest {
			r := e.publishReq("hf-a", "team-a", "p")
			r.Readonly = false
			return r
		}, codes.InvalidArgument},
		{"block volume", func(e *env) *csi.NodePublishVolumeRequest {
			r := e.publishReq("hf-a", "team-a", "p")
			r.VolumeCapability = &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}}
			return r
		}, codes.InvalidArgument},
		{"target outside the kubelet's pods dir", func(e *env) *csi.NodePublishVolumeRequest {
			r := e.publishReq("hf-a", "team-a", "p")
			r.TargetPath = filepath.Join(e.kubelet, "plugins", "x")
			return r
		}, codes.InvalidArgument},
		{"bad revision name", func(e *env) *csi.NodePublishVolumeRequest { return e.publishReq("../hf-a", "team-a", "p") }, codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			_, err := e.srv.NodePublishVolume(t.Context(), tc.req(e))
			if got := status.Code(err); got != tc.code {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.code)
			}
			if e.kernel.binds != 0 || len(e.warmer.calls) != 0 {
				t.Errorf("refused publish made %d binds and %d warm calls", e.kernel.binds, len(e.warmer.calls))
			}
		})
	}
}

// The message of a refusal goes to the pod's namespace, which may be a tenant's. Only a namespace that the revision's
// ModelRevision lists learns that the revision is not placed on the node, or not complete there. Any other gets a
// message made only of what its pod sent and the node it runs on, whatever the revision's state.
func TestRefusalMessages(t *testing.T) {
	deny := func(ns, rev string) string {
		return fmt.Sprintf("rpc error: code = PermissionDenied desc = namespace %s may not mount revision %s on node %s", ns, rev, node)
	}
	notPlaced := func(rev string) string {
		return fmt.Sprintf("rpc error: code = FailedPrecondition desc = revision %s is not placed on node %s: see the ModelCache's status", rev, node)
	}
	for _, tc := range []struct {
		name    string
		rev, ns string
		setup   func(e *env)
		want    string
	}{
		{"authorized, not placed on the node", "hf-c", "team-a", nil, notPlaced("hf-c")},
		{"authorized, complete on disk but out of the spec", "hf-a", "team-a", func(e *env) {
			e.changeSpec(func(revs []v1alpha1.NodeRevision) []v1alpha1.NodeRevision { return revs[1:] })
		}, notPlaced("hf-a")},
		{"authorized, placed and not complete, as after a failed fetch", "hf-b", "team-a", nil,
			fmt.Sprintf("rpc error: code = FailedPrecondition desc = revision hf-b is not complete on node %s", node)},
		{"authorized in the ModelRevision, placed without the namespace", "hf-b", "team-c", func(e *env) {
			e.authorizeRevision("hf-b", "team-a", "team-c")
		}, deny("team-c", "hf-b")},
		{"not authorized, another tenant's, not placed on the node", "hf-c", "team-b", nil, deny("team-b", "hf-c")},
		{"not authorized, placed and complete", "hf-a", "team-b", nil, deny("team-b", "hf-a")},
		{"not authorized, placed and not complete", "hf-b", "team-b", nil, deny("team-b", "hf-b")},
		{"not authorized, being fetched", "hf-a", "team-b", func(e *env) { e.t.Cleanup(e.st.Lock(e.rev)) }, deny("team-b", "hf-a")},
		{"revision unknown", "hf-x", "team-a", nil, deny("team-a", "hf-x")},
		{"ModelRevision unreadable", "hf-c", "team-a", func(e *env) {
			e.srv.api = interceptor.NewClient(e.nodes.(client.WithWatch), interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return errors.New("dial tcp: connection refused")
				},
			})
		}, deny("team-a", "hf-c")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.setup != nil {
				tc.setup(e)
			}
			// A refusal that waited for the fetch would end with the context instead.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := e.srv.NodePublishVolume(ctx, e.publishReq(tc.rev, tc.ns, "p"))
			if err == nil || err.Error() != tc.want {
				t.Errorf("err = %v, want %s", err, tc.want)
			}
			if e.kernel.binds != 0 || len(e.warmer.calls) != 0 || e.notified != 0 {
				t.Errorf("refused publish made %d binds, %d warm calls and %d notifications", e.kernel.binds, len(e.warmer.calls), e.notified)
			}
		})
	}
}

func (e *env) changeSpec(change func(revs []v1alpha1.NodeRevision) []v1alpha1.NodeRevision) {
	e.t.Helper()
	var nc v1alpha1.NodeCache
	if err := e.nodes.Get(e.t.Context(), client.ObjectKey{Name: node}, &nc); err != nil {
		e.t.Fatal(err)
	}
	nc.Spec.Revisions = change(nc.Spec.Revisions)
	if err := e.nodes.Update(e.t.Context(), &nc); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) authorizeRevision(rev string, nss ...string) {
	e.t.Helper()
	var mr v1alpha1.ModelRevision
	if err := e.nodes.Get(e.t.Context(), client.ObjectKey{Name: rev}, &mr); err != nil {
		e.t.Fatal(err)
	}
	mr.Status.AuthorizedNamespaces = nss
	if err := e.nodes.Update(e.t.Context(), &mr); err != nil {
		e.t.Fatal(err)
	}
}

// A fetch holds the revision's lock, often for longer than the kubelet waits. The call must end with the kubelet's
// patience, not with the fetch, or every retry would leave one more behind.
func TestPublishGivesUpWithTheKubelet(t *testing.T) {
	e := newEnv(t)
	defer e.st.Lock(e.rev)()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := e.srv.NodePublishVolume(ctx, e.publishReq("hf-a", "team-a", "p1"))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("did not wait for the fetch: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Errorf("err = %v, want Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waits for the fetch")
	}
	e.wantNothingPublished()
}

// The pod may be gone when the kubelet has given up, and a mount made for it would keep the revision in use for ever.
func TestAbandonedPublishMountsNothing(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 20 { // the lock is free and the context over: either may be seen first
		if _, err := e.srv.NodePublishVolume(ctx, e.publishReq("hf-a", "team-a", "p1")); status.Code(err) != codes.Canceled {
			t.Fatalf("err = %v, want Canceled", err)
		}
	}
	e.wantNothingPublished()
}

// A pod that waits for a fetch was authorized before it waited. Access taken away meanwhile must still keep it out.
func TestPublishRecheckedAfterWaitingForAFetch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(e *env)
		code   codes.Code
	}{
		{"namespace revoked", func(e *env) {
			e.changeSpec(func(revs []v1alpha1.NodeRevision) []v1alpha1.NodeRevision {
				revs[0].AuthorizedNamespaces = []string{"team-b"}
				return revs
			})
		}, codes.PermissionDenied},
		{"revision left the spec", func(e *env) {
			e.changeSpec(func(revs []v1alpha1.NodeRevision) []v1alpha1.NodeRevision { return revs[1:] })
		}, codes.FailedPrecondition},
		{"revision left the spec and the namespace lost it", func(e *env) {
			e.changeSpec(func(revs []v1alpha1.NodeRevision) []v1alpha1.NodeRevision { return revs[1:] })
			e.authorizeRevision("hf-a", "team-c")
		}, codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			unlock := e.st.Lock(e.rev)
			done := make(chan error, 1)
			go func() {
				_, err := e.srv.NodePublishVolume(t.Context(), e.publishReq("hf-a", "team-a", "p1"))
				done <- err
			}()
			select {
			case err := <-done:
				t.Fatalf("did not wait for the fetch: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			tc.change(e)
			unlock()
			select {
			case err := <-done:
				if status.Code(err) != tc.code {
					t.Errorf("err = %v, want %v", err, tc.code)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("publish still waits after the fetch ended")
			}
			e.wantNothingPublished()
		})
	}
}

func (e *env) wantNothingPublished() {
	e.t.Helper()
	if n := e.inUse()[e.rev]; n != 0 || len(e.warmer.calls) != 0 || e.notified != 0 {
		e.t.Errorf("%d mounts, %d warms and %d notifications for an abandoned publish", n, len(e.warmer.calls), e.notified)
	}
}

func TestRemoveRefusedWhileMounted(t *testing.T) {
	e := newEnv(t)
	if _, err := e.srv.NodePublishVolume(t.Context(), e.publishReq("hf-a", "team-a", "pod-1")); err != nil {
		t.Fatal(err)
	}
	busy := errors.New("in use")
	guard := func() error {
		if e.inUse()[e.rev] > 0 {
			return busy
		}
		return nil
	}
	if err := e.st.Remove(e.rev, guard); !errors.Is(err, busy) {
		t.Fatalf("Remove while mounted: err = %v, want refused", err)
	}
	if _, err := e.st.Path(e.rev); err != nil {
		t.Fatalf("revision gone after a refused Remove: %v", err)
	}
	e.unpublish("pod-1")
	if err := e.st.Remove(e.rev, guard); err != nil {
		t.Fatalf("Remove after the last unpublish: %v", err)
	}
	if _, err := e.st.Path(e.rev); !errors.Is(err, store.ErrNotReady) {
		t.Errorf("Path after Remove: err = %v, want ErrNotReady", err)
	}
}

// A reader reads the revision through a hostPath, which the agent's mount table does not show. It still holds the
// revision, so the revision must not be removed under it.
func TestReaderCountsAsInUse(t *testing.T) {
	e := newEnv(t)
	e.warmer.readers = map[manifest.RevisionName]int32{e.rev: 1}
	if n := e.inUse()[e.rev]; n != 1 {
		t.Fatalf("inUse with a reader and no mount = %d, want 1", n)
	}
	if _, err := e.srv.NodePublishVolume(t.Context(), e.publishReq("hf-a", "team-a", "pod-1")); err != nil {
		t.Fatal(err)
	}
	if n := e.inUse()[e.rev]; n != 2 {
		t.Fatalf("inUse with a reader and a mount = %d, want 2", n)
	}
	e.unpublish("pod-1")
	e.warmer.readers = nil
	if n := e.inUse()[e.rev]; n != 0 {
		t.Errorf("inUse after the reader and the mount are gone = %d, want 0", n)
	}
}

func TestIdentity(t *testing.T) {
	e := newEnv(t)
	info, err := e.srv.GetPluginInfo(t.Context(), &csi.GetPluginInfoRequest{})
	if err != nil || info.GetName() != DriverName {
		t.Errorf("GetPluginInfo = %v, %v", info, err)
	}
	n, err := e.srv.NodeGetInfo(t.Context(), &csi.NodeGetInfoRequest{})
	if err != nil || n.GetNodeId() != node {
		t.Errorf("NodeGetInfo = %v, %v", n, err)
	}
}
