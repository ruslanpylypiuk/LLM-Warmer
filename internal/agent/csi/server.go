// Package csi is the agent's CSI node plugin. It hands a pod a complete revision from the node store as a read-only
// bind mount, if the pod's namespace may use that revision on this node, and reads which revisions pods mount from the
// kernel's mount table, so nothing is counted in memory and an agent restart loses nothing.
//
// It also hands a pod whose namespace opted in a private compile cache volume (docs/decisions/0003-compile-cache.md):
// a read-write ext4 filesystem in a sparse file of a fixed size, the cap, mounted through a loop device, and seeded
// with the tree that the node's NodeCache lists for the pod's key, if one is on disk. On disk:
//
//	scratch/<pod UID>/pod          the pod, the revision, the key and the target, as the kubelet gave them
//	scratch/<pod UID>/volume.img   the filesystem
//	scratch/<pod UID>/seed         the name of the tree copied in, empty when the volume started empty
//
// The mount table says whether a volume is published, and the pod file which target it is for. Capture answers a
// request to store a published volume as a tree.
package csi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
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
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/compile"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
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
	// MountNewVolume formats image, an empty sparse file, as ext4, opens its root to every user, calls fill with the
	// root open, and only then mounts it on target, nosuid and nodev. An error from fill mounts nothing. The loop
	// device it goes through is released at the last unmount.
	MountNewVolume(image, target string, fill func(root *os.File) error) error
	Unmount(target string) error
	// MountInfo returns /proc/self/mountinfo.
	MountInfo() ([]byte, error)
}

// PodInfo is the pod a volume is published for.
type PodInfo struct {
	Namespace      string `json:"namespace"`
	Name           string `json:"name"`
	UID            string `json:"uid"`
	ServiceAccount string `json:"serviceAccount"`
}

// Warmer is told of every successful publish, including a repeated one, so it must be idempotent. It is told under
// the revision's lock, so it must not block.
type Warmer interface {
	OnPublish(ctx context.Context, rev manifest.RevisionName, pod PodInfo)
	// Readers counts the pods it runs that still read each revision. They read it through a hostPath, which the
	// agent's mount table does not show. A revision counts from the OnPublish that may start its reader, so a Remove
	// that takes the lock after the publish finds it held, even once the publishing pod has unmounted.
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
	// CompileVolumeBytes is the size of each compile cache volume. 0 refuses every read-write volume.
	CompileVolumeBytes int64
	// Trees are the node's compile cache trees, which new compile cache volumes are seeded from.
	Trees *compile.Store
	// GPU reads the node's GPUs, the node's part of a tree's name. Nil reads none, as on a node without an NVIDIA
	// driver.
	GPU     func() (*v1alpha1.NodeGPU, error)
	Version string
}

// Server is the Identity and Node service. Publishing a revision holds the store's lock on it, and so does removing
// it, so a revision is never removed while a publish of it is half done, nor before the warmer holds it.
type Server struct {
	csi.UnimplementedIdentityServer
	csi.UnimplementedNodeServer

	store   *store.Store
	nodes   client.Reader
	api     client.Reader
	mounter Mounter
	warmer  Warmer
	// notify is called after every publish and unpublish, so the agent reports inUse and removes what was kept.
	notify func()
	cfg    Config
	log    logr.Logger

	// targets is held while a target is mounted or unmounted, so an unpublish never runs in the middle of a publish.
	targets sync.Mutex
}

// New returns a Server. nodes reads this node's NodeCache, whose spec says which namespaces may mount what. api reads
// from the API server, by name, the ModelRevision of a refused mount, which chooses only the refusal's message: a cache
// would hold every ModelRevision in the cluster.
func New(st *store.Store, nodes, api client.Reader, m Mounter, w Warmer, notify func(), cfg Config, log logr.Logger) *Server {
	return &Server{store: st, nodes: nodes, api: api, mounter: m, warmer: w, notify: notify, cfg: cfg, log: log}
}

// Serve answers on a unix socket until ctx ends.
func (s *Server) Serve(ctx context.Context, socket string) error {
	if err := os.Remove(socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := s.sweepScratch(); err != nil {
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
	case pod.Namespace == "":
		return status.Errorf(codes.PermissionDenied, "the request names no pod namespace; the %s CSIDriver needs podInfoOnMount: true", DriverName)
	}
	rev, err := manifest.ParseRevisionName(req.GetVolumeContext()[attrRevision])
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "volume attribute %q: %v", attrRevision, err)
	}
	if !req.GetReadonly() {
		return s.publishCompile(ctx, req, rev, pod)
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
	if err == nil {
		s.warmer.OnPublish(ctx, rev, pod)
	}
	unlock()
	if err != nil {
		return err
	}
	s.notify()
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

// authorize lets ns mount rev only if this node's NodeCache spec lists ns for rev. A refused namespace that the
// revision's ModelRevision lists is told that the revision is not placed here, when the spec does not name it. Any
// other refused namespace gets one message whatever the revision's state, so it learns nothing about the revision.
func (s *Server) authorize(ctx context.Context, rev manifest.RevisionName, ns string) error {
	nc, err := s.nodeCache(ctx)
	if err != nil {
		return err
	}
	r := revisionOf(nc, rev)
	switch {
	case slices.Contains(r.AuthorizedNamespaces, ns):
		return nil
	case r.Name == "" && s.revisionAuthorizes(ctx, rev, ns):
		return status.Errorf(codes.FailedPrecondition, "revision %s is not placed on node %s: see the ModelCache's status", rev, s.cfg.NodeName)
	}
	return status.Errorf(codes.PermissionDenied, "namespace %s may not mount revision %s on node %s", ns, rev, s.cfg.NodeName)
}

// revisionAuthorizes reports whether the ModelRevision rev lists ns. A read that fails reads as no, since an error
// would tell any namespace that rev is not in this node's spec.
func (s *Server) revisionAuthorizes(ctx context.Context, rev manifest.RevisionName, ns string) bool {
	var mr v1alpha1.ModelRevision
	if err := s.api.Get(ctx, client.ObjectKey{Name: rev.String()}, &mr); err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.Info("cannot read the ModelRevision of a refused mount", "revision", rev.String(), "err", err.Error())
		}
		return false
	}
	return slices.Contains(mr.Status.AuthorizedNamespaces, ns)
}

func (s *Server) nodeCache(ctx context.Context) (*v1alpha1.NodeCache, error) {
	var nc v1alpha1.NodeCache
	if err := s.nodes.Get(ctx, client.ObjectKey{Name: s.cfg.NodeName}, &nc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.PermissionDenied, "node %s has no NodeCache", s.cfg.NodeName)
		}
		return nil, status.Errorf(codes.Unavailable, "read NodeCache %s: %v", s.cfg.NodeName, err)
	}
	return &nc, nil
}

// revisionOf returns the spec entry for rev, or an empty one when the spec does not name rev.
func revisionOf(nc *v1alpha1.NodeCache, rev manifest.RevisionName) v1alpha1.NodeRevision {
	i := slices.IndexFunc(nc.Spec.Revisions, func(r v1alpha1.NodeRevision) bool { return r.Name == rev.String() })
	if i < 0 {
		return v1alpha1.NodeRevision{}
	}
	return nc.Spec.Revisions[i]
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
	// Any target of the pod may be its compile cache volume's, and the request does not say.
	dir := s.scratchDir(target)
	if rec, err := readRecord(dir); err != nil || rec.Target == target {
		if err := os.RemoveAll(dir); err != nil {
			return status.Error(codes.Internal, err.Error())
		}
	}
	s.notify()
	return nil
}

// volumeRecord is scratch/<pod UID>/pod: what a compile cache volume was published for, as the kubelet gave it.
type volumeRecord struct {
	PodInfo
	Revision   string `json:"revision"`
	CompileKey string `json:"compileKey"`
	Target     string `json:"target"`
}

// publishCompile gives a pod its compile cache volume, in the order of 0003: the mount table first, so that a repeated
// call changes nothing under an engine that may already write, then the opt-in, then a new volume with the tree that
// matches, if any, copied in.
func (s *Server) publishCompile(ctx context.Context, req *csi.NodePublishVolumeRequest, rev manifest.RevisionName, pod PodInfo) error {
	key, err := compilekey.VolumeKey(req.GetVolumeContext())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	switch {
	case s.cfg.CompileVolumeBytes == 0:
		return status.Errorf(codes.FailedPrecondition, "the compile cache is off on node %s", s.cfg.NodeName)
	case pod.ServiceAccount == "":
		return status.Errorf(codes.PermissionDenied, "the request names no service account; the %s CSIDriver needs podInfoOnMount: true", DriverName)
	}
	target := req.GetTargetPath()
	s.targets.Lock()
	defer s.targets.Unlock()
	// Past this point an unpublish of the target waits for the publish. One that came first may have run already.
	if ctx.Err() != nil {
		return status.FromContextError(ctx.Err()).Err()
	}
	t, err := s.mounts()
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if e, ok := t.at(target); ok {
		if e.isCompileVolume() {
			return nil
		}
		return status.Errorf(codes.AlreadyExists, "%s already holds another mount", target)
	}
	nc, err := s.nodeCache(ctx)
	if err != nil {
		return err
	}
	if !slices.Contains(revisionOf(nc, rev).CompileNamespaces, pod.Namespace) {
		return status.Errorf(codes.PermissionDenied, "namespace %s has not opted in to the compile cache of revision %s on node %s: no ModelCache of the revision there says compileCache: Capture",
			pod.Namespace, rev, s.cfg.NodeName)
	}
	dir := s.scratchDir(target)
	if rec, err := readRecord(dir); err == nil && rec.Target != target {
		if e, ok := t.at(rec.Target); ok && e.isCompileVolume() {
			return status.Errorf(codes.AlreadyExists, "pod %s/%s already has a compile cache volume", pod.Namespace, pod.Name)
		}
	}
	// What an earlier attempt left is never reused: the volume it made was never mounted, so no engine wrote to it.
	if err := os.RemoveAll(dir); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	rec := volumeRecord{PodInfo: pod, Revision: rev.String(), CompileKey: key.String(), Target: target}
	if err := s.newVolume(dir, rec, s.seed(nc, rec, key)); err != nil {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			s.log.Error(rmErr, "remove the scratch of a volume that was not mounted", "dir", dir)
		}
		return status.Error(codes.Internal, err.Error())
	}
	return nil
}

const (
	recordName = "pod"
	volumeName = "volume.img"
	seedName   = "seed"
)

// seed returns the entry whose tree a new volume of rec starts from, or nil. The agent computes the tree's name again,
// from the scope the kubelet gave, the volume's revision and key, its own node class and the entry's digest, and takes
// the entry only under that name. An entry that lies about any of them names no tree.
func (s *Server) seed(nc *v1alpha1.NodeCache, rec volumeRecord, key compilekey.Key) *v1alpha1.NodeCompileCache {
	i := slices.IndexFunc(nc.Spec.CompileCaches, func(e v1alpha1.NodeCompileCache) bool {
		return e.Namespace == rec.Namespace && e.ServiceAccount == rec.ServiceAccount && e.Revision == rec.Revision && e.PodKey == rec.CompileKey
	})
	if i < 0 {
		return nil
	}
	e := &nc.Spec.CompileCaches[i]
	log := s.log.WithValues("tree", e.Name, "pod", rec.Namespace+"/"+rec.Name)
	digest, err := manifest.ParseDigest(e.ManifestDigest)
	if err != nil {
		log.Info("compile cache entry has a bad manifest digest; the volume starts empty", "err", err.Error())
		return nil
	}
	var gpu *v1alpha1.NodeGPU
	if s.cfg.GPU != nil {
		if gpu, err = s.cfg.GPU(); err != nil {
			log.Info("cannot read the node's GPUs; the volume starts empty", "err", err.Error())
			return nil
		}
	}
	t := compilekey.Tree{Namespace: rec.Namespace, ServiceAccount: rec.ServiceAccount, Revision: rec.Revision, Key: key, Node: compilekey.NodeClassOf(gpu), Manifest: digest}
	if t.Name() != e.Name {
		log.Info("compile cache entry names a tree this node does not compute for the pod; the volume starts empty", "computed", t.Name())
		return nil
	}
	return e
}

// newVolume writes the record, then a sparse file of the cap's size, makes a new filesystem in that file, copies the
// seed's tree into it if there is one, writes the seed file, and only then mounts it on the record's target, so a
// mounted volume always has its seed file. Nothing is synced: a crash loses only a volume that no engine has written
// to, and the next publish starts over.
func (s *Server) newVolume(dir string, rec volumeRecord, seed *v1alpha1.NodeCompileCache) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, recordName), b, 0o600); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, volumeName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(s.cfg.CompileVolumeBytes)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(rec.Target, 0o750); err != nil {
		return err
	}
	return s.mounter.MountNewVolume(filepath.Join(dir, volumeName), rec.Target, func(root *os.File) error {
		name, err := s.fill(root, seed)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, seedName), []byte(name), 0o600)
	})
}

// fill copies the seed's tree into the volume open as root, and returns its name, or "" when the tree is not on disk.
// A tree that does not copy, as one larger than the volume, is no use to any pod here: it loses its marker, so the
// kubelet's next try starts empty and the agent deletes the tree.
func (s *Server) fill(root *os.File, seed *v1alpha1.NodeCompileCache) (string, error) {
	if seed == nil {
		return "", nil
	}
	digest, _ := manifest.ParseDigest(seed.ManifestDigest)
	switch err := s.cfg.Trees.Copy(seed.Name, digest, root); {
	case errors.Is(err, compile.ErrNotFound):
		s.log.Info("compile cache tree is not on disk; the volume starts empty", "tree", seed.Name)
		return "", nil
	case err != nil:
		if dErr := s.cfg.Trees.Discard(seed.Name); dErr != nil {
			s.log.Error(dErr, "discard a compile cache tree that does not copy", "tree", seed.Name)
		}
		return "", fmt.Errorf("copy compile cache tree %s: %w", seed.Name, err)
	}
	s.log.Info("seeded compile cache volume", "tree", seed.Name, "files", seed.Files, "bytes", seed.Bytes)
	return seed.Name, nil
}

func readRecord(dir string) (volumeRecord, error) {
	var rec volumeRecord
	b, err := os.ReadFile(filepath.Join(dir, recordName))
	if err != nil {
		return rec, err
	}
	return rec, json.Unmarshal(b, &rec)
}

// sweepScratch deletes the scratch of every compile cache volume that is not mounted, as one whose unpublish an agent
// restart cut short. It runs before the plugin serves, so no publish is under way. A volume's loop device needs no
// release here: the kernel releases it at its last unmount, or when the process that attached it exits unmounted.
func (s *Server) sweepScratch() error {
	root := s.scratchRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	t, err := s.mounts()
	if err != nil {
		return err
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		dir := filepath.Join(root, d.Name())
		if rec, err := readRecord(dir); err == nil {
			if e, ok := t.at(rec.Target); ok && e.isCompileVolume() {
				continue
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		s.log.Info("removed the scratch of an unmounted compile cache volume", "dir", dir)
	}
	return nil
}

func (s *Server) scratchRoot() string { return filepath.Join(s.cfg.StoreDir, "scratch") }

// scratchDir is the scratch of the pod whose volume target is. Every target is <kubelet>/pods/<pod UID>/volumes/...
func (s *Server) scratchDir(target string) string {
	uid, _, _ := strings.Cut(strings.TrimPrefix(target, s.podsDir()+"/"), "/")
	return filepath.Join(s.scratchRoot(), uid)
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
