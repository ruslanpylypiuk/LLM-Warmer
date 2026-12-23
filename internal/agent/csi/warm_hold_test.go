package csi

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/go-logr/logr"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// holdingWarmer holds each revision it is told of, as a warmer does from OnPublish until the reader it starts ends.
type holdingWarmer struct {
	held map[manifest.RevisionName]int32
}

func (w *holdingWarmer) OnPublish(_ context.Context, rev manifest.RevisionName, _ PodInfo) {
	w.held[rev]++
}

func (w *holdingWarmer) Readers() (map[manifest.RevisionName]int32, error) {
	return maps.Clone(w.held), nil
}

var errHeld = errors.New("held")

// A Remove that waited for a publish's lock runs as soon as the publish lets go of it. By then the pod's mount may be
// gone already, as when the kubelet gave up on the publish and unpublished. The warmer must hold the revision by
// then, or the Remove deletes the files its reader is about to read.
func TestRemoveRightAfterAPublishFindsTheWarmersHold(t *testing.T) {
	e := newEnv(t)
	w := &holdingWarmer{held: map[manifest.RevisionName]int32{}}
	var removeErr error
	ran := false
	// The server calls notify first thing after it releases the revision's lock.
	afterUnlock := func() {
		if ran {
			return
		}
		ran = true
		e.unpublish("pod-1")
		removeErr = e.st.Remove(e.rev, func() error {
			n, err := e.srv.InUse()
			if err != nil {
				return err
			}
			if n[e.rev] > 0 {
				return errHeld
			}
			return nil
		})
	}
	e.srv = New(e.st, e.nodes, e.nodes, e.kernel, w, afterUnlock, Config{NodeName: node, StoreDir: e.root, KubeletDir: e.kubelet, Version: "test"}, logr.Discard())
	if _, err := e.srv.NodePublishVolume(t.Context(), e.publishReq("hf-a", "team-a", "pod-1")); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("the publish released the revision's lock without notifying")
	}
	if !errors.Is(removeErr, errHeld) {
		t.Errorf("Remove right after the publish = %v, want refused while the warmer holds the revision", removeErr)
	}
	if _, err := e.st.Path(e.rev); err != nil {
		t.Errorf("revision gone after a publish handed it to the warmer: %v", err)
	}
}
