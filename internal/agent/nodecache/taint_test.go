package nodecache

import (
	"fmt"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/placement"
)

// taintHeld says whether placement keeps the warming taint of the agent's node, given the agent's NodeCache, on a node
// that holds the revision of the one cache that targets it, which lists the NodeCache's images.
func taintHeld(t *testing.T, nc *v1alpha1.NodeCache, now time.Time) bool {
	t.Helper()
	gpu := map[string]string{"gpu": "true"}
	n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node, UID: "uid-node", Labels: map[string]string{"gpu": "true", placement.LabelPrefix + "r1": placement.LabelValue}},
		Spec:   corev1.NodeSpec{Taints: []corev1.Taint{{Key: placement.WarmingTaint, Effect: corev1.TaintEffectNoSchedule}}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	c := v1alpha1.ModelCache{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "qwen", Generation: 1, CreationTimestamp: metav1.NewTime(t0)},
		Spec:   v1alpha1.ModelCacheSpec{Placement: v1alpha1.Placement{NodeSelector: gpu}, Rollout: v1alpha1.Rollout{MaxConcurrentNodes: 4}},
		Status: v1alpha1.ModelCacheStatus{ResolvedRevision: "r1"}}
	for _, im := range nc.Spec.Images {
		c.Spec.Images = append(c.Spec.Images, im.Ref)
	}
	rev := v1alpha1.ModelRevision{ObjectMeta: metav1.ObjectMeta{Name: "r1"},
		Spec:   v1alpha1.ModelRevisionSpec{Files: []v1alpha1.RevisionFile{{Path: "model.safetensors", Size: 1 << 30}}},
		Status: v1alpha1.ModelRevisionStatus{Mirror: &v1alpha1.Mirror{URI: "s3://mirror/modelwarm"}}}
	held := nc.DeepCopy()
	held.Annotations = map[string]string{v1alpha1.PlacedAnnotationPrefix + "r1": t0.UTC().Format(time.RFC3339)}
	held.Spec.Revisions = []v1alpha1.NodeRevision{{Name: "r1", Warm: v1alpha1.WarmOnMount, Source: v1alpha1.SourceMirror}}
	verified := metav1.NewTime(t0)
	held.Status.Revisions = []v1alpha1.NodeRevisionStatus{{Name: "r1", Phase: v1alpha1.PhaseReady, VerifiedAt: &verified}}
	held.Status.CapacityBytes, held.Status.FreeBytes = 1000<<30, 100<<30
	ch := placement.Plan(v1alpha1.SourceOrigin, 0, true, []corev1.Node{n}, []v1alpha1.ModelCache{c},
		[]v1alpha1.ModelRevision{rev}, []v1alpha1.NodeCache{*held}, now)
	return !slices.Contains(ch.Untaint, node)
}

// Two images the node can never pull, the second listed 6 minutes after the first, so their retries do not line up.
// The warming taint goes once each has outlived one pull deadline, and stays gone through hours of retries: a retry
// says Failed, not Pulling.
func TestUnpullableImagesLetTheWarmingTaintGo(t *testing.T) {
	e := newEnv(t)
	second := t0.Add(6 * time.Minute)
	e.setImages(img(1))
	var freed time.Time
	for ; e.now.Before(t0.Add(4 * time.Hour)); e.now = e.now.Add(5 * time.Second) {
		if e.now.Equal(second) {
			nc := e.nodeCache()
			nc.Spec.Images = append(nc.Spec.Images, v1alpha1.NodeImage{Ref: img(2), PlacedAt: metav1.NewTime(second)})
			if err := e.c.Update(t.Context(), nc); err != nil {
				t.Fatal(err)
			}
		}
		starts, _, _ := e.pull()
		e.events()
		for _, ref := range starts {
			// The kubelet shows the reader, waiting on a pull that never works.
			r := e.running(ref)
			r.UID = types.UID(fmt.Sprintf("uid-%s-%d", ref, e.now.Unix()))
			r.Message = "ImagePullBackOff: Back-off pulling image"
			e.pulls.set(r)
		}
		held := taintHeld(t, e.nodeCache(), e.now)
		switch {
		case held && !freed.IsZero():
			t.Fatalf("at %v the taint is held again, after it went at %v: status.images = %+v", e.now.Sub(t0), freed.Sub(t0), e.images())
		case !held && freed.IsZero():
			freed = e.now
		}
	}
	// The second image's first reader is created at once and fails at the deadline; the next pass sees it.
	if freed.IsZero() {
		t.Fatalf("the taint stayed for 4 hours: status.images = %+v", e.images())
	}
	if limit := second.Add(15*time.Minute + 5*time.Second); freed.After(limit) {
		t.Fatalf("the taint went at %v, want by %v", freed.Sub(t0), limit.Sub(t0))
	}
	for _, st := range e.images() {
		if st.Phase != v1alpha1.ImageFailed {
			t.Errorf("after 4 hours: %+v, want Failed", st)
		}
	}
}
