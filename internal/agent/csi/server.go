// Package csi is the agent's CSI node plugin. It hands a pod a complete revision from the node store as a read-only
// bind mount, if the pod's namespace may use that revision on this node, and reads which revisions pods mount from the
// kernel's mount table, so nothing is counted in memory and an agent restart loses nothing.
package csi

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path"
	"slices"
	"sync"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

// DriverName is the CSIDriver object's name, and what pods put in their volume's csi.driver.
const DriverName = v1alpha1.CSIDriver

// Volume attributes. The pod ones come from the kubelet because the CSIDriver sets podInfoOnMount.
const (
	attrRevision       = v1alpha1.CSIRevisionAttribute
	attrPodNamespace   = "csi.storage.k8s.io/pod.namespace"
	attrPodName        = "csi.storage.k8s.io/pod.name"
	attrPodUID         = "csi.storage.k8s.io/pod.uid"
	attrServiceAccount = "csi.storage.k8s.io/serviceAccount.name"
)

// Mounter is the kernel's side of a publish.
type Mounter interface {
	// BindReadOnly bind-mounts source onto target, read-only, nosuid and nodev.
	BindReadOnly(source, target string) error
	Unmount(target string) error
	// MountInfo returns /proc/self/mountinfo.
	MountInfo() ([]byte, error)
}

// PodInfo is the pod a volume is published for.
type PodInfo struct {
	Namespace, Name, UID, ServiceAccount string
}

// Warmer is told of every successful publish, including a repeated one, so it must be idempotent. It runs before
// NodePublishVolume returns, so it must not block.
type Warmer interface {
	OnPublish(ctx context.Context, rev manifest.RevisionName, pod PodInfo)
	// Readers counts the pods it runs that still read each revision. They read it through a hostPath, which the
	// agent's mount table does not show.
	Readers() (map[manifest.RevisionName]int32, error)
}

// NoWarm is the default Warmer: files are read from disk when the engine reads them.
type NoWarm struct{}

func (NoWarm) OnPublish(context.Context, manifest.RevisionName, PodInfo) {}

func (NoWarm) Readers() (map[manifest.RevisionName]int32, error) { return nil, nil }

type Config struct {
	NodeName string
	// StoreDir is the store root as the agent sees it.
	StoreDir string
	// KubeletDir is the kubelet's root dir, mounted at the same path in the agent. Targets lie in its pods/ dir.
	KubeletDir string
	Version    string
}

// Server is the Identity and Node service. Publishing a revision holds the store's lock on it, and so does removing
// it, so a revision is never removed while a publish of it is half done.
type Server struct {
	csi.UnimplementedIdentityServer
	csi.UnimplementedNodeServer

	store   *store.Store
	nodes   client.Reader
	mounter Mounter
	warmer  Warmer
	// notify is called after every publish and unpublish, so the agent reports inUse and removes what was kept.
	notify func()
	cfg    Config
	log    logr.Logger

	// targets is held while a target is mounted or unmounted, so an unpublish never runs in the middle of a publish.
	targets sync.Mutex
}

// New returns a Server. nodes reads this node's NodeCache, whose spec says which namespaces may mount what.
func New(st *store.Store, nodes client.Reader, m Mounter, w Warmer, notify func(), cfg Config, log logr.Logger) *Server {
	return &Server{store: st, nodes: nodes, mounter: m, warmer: w, notify: notify, cfg: cfg, log: log}
}

// Serve answers on a unix socket until ctx ends.
func (s *Server) Serve(ctx context.Context, socket string) error {
	if err := os.Remove(socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	lis, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	g := grpc.NewServer()
	csi.RegisterIdentityServer(g, s)
	csi.RegisterNodeServer(g, s)
	go func() {
		<-ctx.Done()
		g.GracefulStop()
	}()
	s.log.Info("CSI node plugin serving", "socket", socket, "driver", DriverName)
	return g.Serve(lis)
}

// InUse counts the pods that mount each revision: through this driver, and the warmer's readers.
func (s *Server) InUse() (map[manifest.RevisionName]int32, error) {
	t, err := s.mounts()
	if err != nil {
		return nil, err
	}
	readers, err := s.warmer.Readers()
	if err != nil {
		return nil, err
	}
	n := t.inUse(s.cfg.StoreDir, s.podsDir())
	for rev, k := range readers {
		n[rev] += k
	}
	return n, nil
}

func (s *Server) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: DriverName, VendorVersion: s.cfg.Version}, nil
}

func (s *Server) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{}, nil
}

func (s *Server) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{}, nil
}

func (s *Server) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: s.cfg.NodeName}, nil
}

func (s *Server) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{}, nil
}

func (s *Server) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	start := time.Now()
	pod := PodInfo{
		Namespace:      req.GetVolumeContext()[attrPodNamespace],
		Name:           req.GetVolumeContext()[attrPodName],
		UID:            req.GetVolumeContext()[attrPodUID],
		ServiceAccount: req.GetVolumeContext()[attrServiceAccount],
	}
	err := s.publish(ctx, req, pod)
	log := s.log.WithValues("target", req.GetTargetPath(), "revision", req.GetVolumeContext()[attrRevision],
		"pod", pod.Namespace+"/"+pod.Name, "seconds", time.Since(start).Seconds())
	if err != nil {
		log.Info("publish refused", "err", err.Error())
		return nil, err
	}
	log.Info("published")
	return &csi.NodePublishVolumeResponse{}, nil
}

func (s *Server) publish(ctx context.Context, req *csi.NodePublishVolumeRequest, pod PodInfo) error {
	target := req.GetTargetPath()
	switch {
	case req.GetVolumeId() == "":
		return status.Error(codes.InvalidArgument, "volume_id is required")
	case !s.isTarget(target):
		return status.Errorf(codes.InvalidArgument, "target_path %q is not under %s", target, s.podsDir())
	case req.GetVolumeCapability().GetMount() == nil:
		return status.Error(codes.InvalidArgument, "only filesystem volumes are supported")
	case !req.GetReadonly():
		return status.Error(codes.InvalidArgument, "model volumes are read-only: set readOnly: true on the csi volume")
	}
	rev, err := manifest.ParseRevisionName(req.GetVolumeContext()[attrRevision])
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "volume attribute %q: %v", attrRevision, err)
	}
	// Checked before the revision is looked at, so a namespace learns nothing about revisions it may not use.
	if err := s.authorize(ctx, rev, pod.Namespace); err != nil {
		return err
	}
	// A fetch holds this lock, so a pod that arrives during one waits here, and the mount follows the end of the fetch.
	unlock, err := s.store.LockContext(ctx, rev)
	if err != nil {
		return status.FromContextError(err).Err()
	}
	err = s.mountLocked(ctx, rev, pod.Namespace, target)
	unlock()
	if err != nil {
		return err
	}
	s.notify()
	s.warmer.OnPublish(ctx, rev, pod)
	return nil
}

// mountLocked binds the complete revision on target. The caller holds the revision's lock.
func (s *Server) mountLocked(ctx context.Context, rev manifest.RevisionName, ns, target string) error {
	// Access may have been taken away while the pod waited for the lock.
	if err := s.authorize(ctx, rev, ns); err != nil {
		return err
	}
	dir, err := s.store.Path(rev)
	switch {
	case err == nil:
		return s.bind(ctx, dir, target)
	case errors.Is(err, store.ErrNotReady):
		return status.Errorf(codes.FailedPrecondition, "revision %s is not complete on node %s", rev, s.cfg.NodeName)
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func (s *Server) authorize(ctx context.Context, rev manifest.RevisionName, ns string) error {
	if ns == "" {
		return status.Errorf(codes.PermissionDenied, "the request names no pod namespace; the %s CSIDriver needs podInfoOnMount: true", DriverName)
	}
	var nc v1alpha1.NodeCache
	if err := s.nodes.Get(ctx, client.ObjectKey{Name: s.cfg.NodeName}, &nc); err != nil {
		if apierrors.IsNotFound(err) {
			return status.Errorf(codes.PermissionDenied, "node %s has no NodeCache", s.cfg.NodeName)
		}
		return status.Errorf(codes.Unavailable, "read NodeCache %s: %v", s.cfg.NodeName, err)
	}
	for _, r := range nc.Spec.Revisions {
		if r.Name == rev.String() && slices.Contains(r.AuthorizedNamespaces, ns) {
			return nil
		}
	}
	return status.Errorf(codes.PermissionDenied, "namespace %s may not mount revision %s on node %s", ns, rev, s.cfg.NodeName)
}

// bind mounts dir on target unless it is there already. The caller holds the revision's lock.
func (s *Server) bind(ctx context.Context, dir, target string) error {
	s.targets.Lock()
	defer s.targets.Unlock()
	// Once the kubelet has given up on this call, it may have unpublished the target of a deleted pod already, and then
	// nothing would ever undo this mount.
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	t, err := s.mounts()
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if e, ok := t.at(target); ok {
		if dev, root, ok := t.locate(dir); ok && e.dev == dev && e.root == root && e.readOnly {
			return nil
		}
		return status.Errorf(codes.AlreadyExists, "%s already holds another mount", target)
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if err := s.mounter.BindReadOnly(dir, target); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return nil
}

func (s *Server) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	start := time.Now()
	err := s.unpublish(req)
	log := s.log.WithValues("target", req.GetTargetPath(), "seconds", time.Since(start).Seconds())
	if err != nil {
		log.Info("unpublish failed", "err", err.Error())
		return nil, err
	}
	log.Info("unpublished")
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// unpublish unmounts the target if it is mounted and removes it if it exists, so a repeated call succeeds.
func (s *Server) unpublish(req *csi.NodeUnpublishVolumeRequest) error {
	target := req.GetTargetPath()
	switch {
	case req.GetVolumeId() == "":
		return status.Error(codes.InvalidArgument, "volume_id is required")
	case !s.isTarget(target):
		return status.Errorf(codes.InvalidArgument, "target_path %q is not under %s", target, s.podsDir())
	}
	s.targets.Lock()
	defer s.targets.Unlock()
	t, err := s.mounts()
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if _, ok := t.at(target); ok {
		if err := s.mounter.Unmount(target); err != nil {
			return status.Error(codes.Internal, err.Error())
		}
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return status.Error(codes.Internal, err.Error())
	}
	s.notify()
	return nil
}

func (s *Server) podsDir() string { return path.Join(s.cfg.KubeletDir, "pods") }

// isTarget reports whether p is a clean path inside the kubelet's pods dir, where every target the kubelet passes is.
func (s *Server) isTarget(p string) bool {
	return p != "" && path.Clean(p) == p && within(p, s.podsDir()) && p != s.podsDir()
}

func (s *Server) mounts() (mountTable, error) {
	b, err := s.mounter.MountInfo()
	if err != nil {
		return nil, err
	}
	return parseMountInfo(b)
}
