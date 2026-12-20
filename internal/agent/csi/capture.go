package csi

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/compile"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// maxMessage is the bound of NodeCaptureStatus.message.
const maxMessage = 256

// Capture answers a request to store a pod's compile cache volume as a tree (0003, "When a capture counts"). The
// request's namespace, service account, revision and pod key must be the ones the kubelet gave when it mounted the
// volume. A volume that started from a tree is checked against that tree instead: the answer counts the files the pod
// wrote that the tree did not hold. node is the node's class, which the new tree's name holds.
//
// Capture takes none of the plugin's locks. It reads the volume through a descriptor of its root, so an unpublish
// meanwhile cannot make it read another directory, and the unmount fails while the files are open, so the kubelet
// tries it again.
func (s *Server) Capture(req v1alpha1.NodeCapture, node compilekey.NodeClass) v1alpha1.NodeCaptureStatus {
	a, err := s.capture(req, node)
	switch {
	case err == nil:
		a.Phase = v1alpha1.CaptureDone
	case errors.Is(err, compile.ErrRefused):
		a = v1alpha1.NodeCaptureStatus{Phase: v1alpha1.CaptureRefused, Message: message(err)}
	default:
		a = v1alpha1.NodeCaptureStatus{Phase: v1alpha1.CaptureFailed, Message: message(err)}
	}
	a.PodUID = req.PodUID
	return a
}

func (s *Server) capture(req v1alpha1.NodeCapture, node compilekey.NodeClass) (v1alpha1.NodeCaptureStatus, error) {
	var none v1alpha1.NodeCaptureStatus
	dir := filepath.Join(s.scratchRoot(), string(req.PodUID))
	rec, err := readRecord(dir)
	switch {
	case filepath.Dir(dir) != s.scratchRoot() || errors.Is(err, fs.ErrNotExist):
		return none, fmt.Errorf("%w: pod %s has no compile cache volume on node %s", compile.ErrRefused, req.PodUID, s.cfg.NodeName)
	case err != nil:
		return none, err
	}
	for _, f := range []struct{ field, req, mounted string }{
		{"namespace", req.Namespace, rec.Namespace},
		{"service account", req.ServiceAccount, rec.ServiceAccount},
		{"revision", req.Revision, rec.Revision},
		{"pod key", req.PodKey, rec.CompileKey},
	} {
		if f.req != f.mounted {
			return none, fmt.Errorf("%w: the request names %s %s, and the kubelet mounted the volume for %s", compile.ErrRefused, f.field, f.req, f.mounted)
		}
	}
	seed, err := os.ReadFile(filepath.Join(dir, seedName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return none, err
	}
	root, err := os.Open(rec.Target)
	if errors.Is(err, fs.ErrNotExist) {
		return none, fmt.Errorf("%w: the compile cache volume of pod %s is not mounted", compile.ErrRefused, req.PodUID)
	}
	if err != nil {
		return none, err
	}
	defer root.Close()

	if len(seed) > 0 {
		n, err := s.cfg.Trees.NewFiles(string(seed), root)
		if errors.Is(err, compile.ErrNotFound) {
			return none, fmt.Errorf("the tree %s that the pod started from is gone", seed)
		}
		return v1alpha1.NodeCaptureStatus{Seed: string(seed), NewFiles: int32(n)}, err
	}
	key, err := compilekey.ParseKey(rec.CompileKey)
	if err != nil {
		return none, err
	}
	c, err := s.cfg.Trees.Capture(root, func(d manifest.Digest) string {
		return compilekey.Tree{Namespace: rec.Namespace, ServiceAccount: rec.ServiceAccount, Revision: rec.Revision, Key: key, Node: node, Manifest: d}.Name()
	})
	if err != nil {
		return none, err
	}
	return v1alpha1.NodeCaptureStatus{
		NewFiles: int32(c.NewFiles), Name: c.Name, ManifestDigest: c.Manifest.String(), Files: int32(c.Files), Bytes: c.Bytes,
	}, nil
}

// message is err's text within the bound of NodeCaptureStatus.message, which counts characters.
func message(err error) string {
	m := err.Error()
	if utf8.RuneCountInString(m) <= maxMessage {
		return m
	}
	return string([]rune(m)[:maxMessage-1]) + "…"
}
