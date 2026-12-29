// Package explain names what made a pod's start slow, or what it still waits on, and what to do about it. Explain is a
// pure function of the facts mwctl gathers: the pod, its events, its cold-start timeline once it is Ready, and the
// ModelWarm objects it depends on when it uses a model.
package explain

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
)

// Facts is what is known about one pod. Only Now and Pod are always set: a read that failed leaves its field empty and
// says so in Unread.
type Facts struct {
	Now time.Time
	Pod corev1.Pod
	// Container is the one whose start is explained: the engine's, as coldstart picks it.
	Container string
	// Events are the pod's. The API server keeps events for an hour.
	Events []corev1.Event
	// Timeline is the pod's cold-start breakdown, nil until the pod is Ready.
	Timeline *coldstart.Timeline
	// Cache is the ModelCache the pod names.
	Cache *v1alpha1.ModelCache
	// Nodes are, while the pod is not scheduled, the nodes its ModelCache selects.
	Nodes []corev1.Node
	// NodeCaches are those of the pod's node, or of the warming Nodes.
	NodeCaches []v1alpha1.NodeCache
	// NodeEvents are the events the agent records on the NodeCache of the pod's node: Warmed, WarmFailed, ImagePulled.
	NodeEvents []corev1.Event
	// Unread says what could not be read, and why.
	Unread []string
}

// Finding is one thing that cost the pod time.
type Finding struct {
	// Phase is the coldstart phase the finding is about or, for a pod that is not Ready, the stage it is in.
	Phase string `json:"phase"`
	// Cost is the time the finding accounts for, measured.
	Cost time.Duration `json:"cost"`
	What string        `json:"what"`
	// Why is the cause as far as the evidence shows. It says "likely" or "unknown" where that is all it can say.
	Why      string   `json:"why"`
	Evidence []string `json:"evidence"`
	Next     string   `json:"next"`
}

type Explanation struct {
	Pod  string `json:"pod"`
	Node string `json:"node,omitempty"`
	// State is Ready, or where the pod's start stands.
	State string `json:"state"`
	Ready bool   `json:"ready"`
	// Elapsed is from the pod's creation to Ready, or to now while it is not Ready.
	Elapsed time.Duration `json:"elapsed"`
	// Findings are ordered by cost, so the first is the bottleneck. Empty when nothing was found worth changing.
	Findings []Finding                 `json:"findings"`
	Phases   []coldstart.PhaseDuration `json:"phases,omitempty"`
	Notes    []string                  `json:"notes,omitempty"`
}

// The thresholds above which a phase is worth a finding. Each is set from what a normal start took in
// docs/baseline.md, on a g5.2xlarge with vLLM and a 15.24 GB model, or is marked as a judgement.
const (
	// A pod for which a node was free was scheduled within the second it was created, in every arm. One that waited
	// for a warming node waited 141 s. 10 s is a judgement.
	slowScheduling = 10 * time.Second
	// An image on the node costs 0 s. The vLLM image took 251 s and 301 s to pull on a new node. 10 s is a judgement.
	slowPull = 10 * time.Second
	// pod-setup and ready-wait took about 3.5 s together. A pod that waited for its node's fetch spent 126 s in
	// ContainerCreating. 10 s is a judgement.
	slowSetup = 10 * time.Second
	// 15.24 GB loaded from RAM in 1.7–1.9 s, about 8 GB/s; from S3 in 14.3 s, 1.1 GB/s; from the node's NVMe in 45.3 s,
	// 336 MB/s. A load under 5 s is not worth changing (a judgement), and one at 2 GB/s or more came from RAM.
	slowLoad = 5 * time.Second
	ramRate  = 2e9
	// vLLM compiled for 22.3 s with an empty cache, and on a hit for 14.4 s with Qwen2.5-7B, which still traces, or
	// 0.24 s with Qwen3-8B. Under 10 s a compile cache saves little. A judgement.
	slowCompile = 10 * time.Second
	// Ready came 1.4 s after vLLM's last log marker with a 1 s readiness probe, and the compile cache gate adds at most
	// 1 s. 10 s is a judgement.
	slowReadyWait = 10 * time.Second
	// captureTimeout is the chart's compileCache.captureTimeout default. A gated pod with no result after twice that
	// likely has no controller to answer it: the factor is a judgement.
	captureTimeout = 30 * time.Second
	// maxFindings is the bottleneck and up to three more.
	maxFindings = 4
)

// A rule returns a finding, or nil when what it looks for did not happen.
type rule func(*view) *Finding

// readyRules explain a pod from its timeline, stuckRules one that is not Ready yet from its status and events.
var (
	readyRules = []rule{scheduling, imagePull, podSetup, modelDownload, weightLoad, compile, readyWait}
	stuckRules = []rule{unscheduled, mountWait, containerWaiting, pulling, notReady}
)

func Explain(f Facts) Explanation {
	v := newView(f)
	e := Explanation{Pod: f.Pod.Namespace + "/" + f.Pod.Name, Node: f.Pod.Spec.NodeName, Findings: []Finding{}}
	_, e.Ready = coldstart.ReadyAt(&f.Pod)
	rules := stuckRules
	if tl := f.Timeline; tl != nil {
		rules = readyRules
		e.Elapsed, e.Phases = tl.Total, tl.Phases
		e.Notes = slices.Clone(tl.Notes)
	} else {
		e.Elapsed = max(f.Now.Sub(f.Pod.CreationTimestamp.Time), 0)
	}
	e.State = v.state()
	e.Notes = append(e.Notes, f.Unread...)
	for _, r := range rules {
		if x := r(v); x != nil {
			e.Findings = append(e.Findings, *x)
		}
	}
	slices.SortStableFunc(e.Findings, func(a, b Finding) int { return cmp.Compare(b.Cost, a.Cost) })
	e.Findings = e.Findings[:min(len(e.Findings), maxFindings)]
	return e
}

// UsesModel reports whether the webhook gave the pod a model, or it asks for one.
func UsesModel(pod *corev1.Pod) bool {
	return pod.Annotations[v1alpha1.CacheAnnotation] != "" || revisionOf(pod) != ""
}

func modelVolume(pod *corev1.Pod) *corev1.Volume {
	for i, vol := range pod.Spec.Volumes {
		if c := vol.CSI; c != nil && c.Driver == v1alpha1.CSIDriver && ptr.Deref(c.ReadOnly, false) {
			return &pod.Spec.Volumes[i]
		}
	}
	return nil
}

func revisionOf(pod *corev1.Pod) string {
	if r := pod.Labels[v1alpha1.RevisionLabel]; r != "" {
		return r
	}
	if c := modelVolume(pod); c != nil {
		return c.CSI.VolumeAttributes[v1alpha1.CSIRevisionAttribute]
	}
	return ""
}

// view is Facts with what the rules look up more than once.
type view struct {
	Facts
	phases   map[coldstart.Phase]time.Duration
	sources  map[coldstart.Phase]string
	revision string
	model    bool
}

func newView(f Facts) *view {
	v := &view{Facts: f, phases: map[coldstart.Phase]time.Duration{}, sources: map[coldstart.Phase]string{},
		revision: revisionOf(&f.Pod), model: UsesModel(&f.Pod)}
	if v.Container == "" {
		v.Container, _ = coldstart.PickEngine(&v.Pod, "")
	}
	if f.Timeline != nil {
		for _, p := range f.Timeline.Phases {
			v.phases[p.Phase] += p.Duration
			v.sources[p.Phase] = p.Source
		}
	}
	return v
}

func (v *view) state() string {
	p := &v.Pod
	if _, ok := coldstart.ReadyAt(p); ok {
		return "Ready"
	}
	if p.Spec.NodeName == "" {
		return "Pending, not scheduled"
	}
	for _, s := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
		if s.State.Waiting != nil && s.State.Waiting.Reason != "" {
			return fmt.Sprintf("%s, %s", p.Status.Phase, s.State.Waiting.Reason)
		}
	}
	if p.Status.Phase == corev1.PodRunning {
		return "Running, not Ready"
	}
	return string(p.Status.Phase)
}

func (v *view) cacheName() string { return v.Pod.Annotations[v1alpha1.CacheAnnotation] }

// patchCache is the kubectl command that sets one field of the pod's ModelCache's spec.
func (v *view) patchCache(field, value string) string {
	return fmt.Sprintf(`kubectl -n %s patch modelcache %s --type=merge -p '{"spec":{"%s":%s}}'`, v.Pod.Namespace, v.cacheName(), field, value)
}

func (v *view) cacheCondition(t string) *metav1.Condition {
	if v.Cache == nil {
		return nil
	}
	return meta.FindStatusCondition(v.Cache.Status.Conditions, t)
}

// cacheEvidence is the ModelCache's Ready condition and node counts.
func (v *view) cacheEvidence() []string {
	mc := v.Cache
	if mc == nil {
		return nil
	}
	n := mc.Status.Nodes
	ev := fmt.Sprintf("ModelCache %s: revision %s, nodes desired %d, ready %d, fetching %d, failed %d, noRoom %d, silent %d",
		mc.Name, mc.Status.ResolvedRevision, n.Desired, n.Ready, n.Fetching, n.Failed, n.NoRoom, n.Silent)
	out := []string{ev}
	if c := v.cacheCondition("Ready"); c != nil {
		out = append(out, strings.TrimSuffix(fmt.Sprintf("ModelCache %s: Ready=%s %s: %s", mc.Name, c.Status, c.Reason, c.Message), ": "))
	}
	return out
}

func (v *view) nodeCache(node string) *v1alpha1.NodeCache {
	i := slices.IndexFunc(v.NodeCaches, func(nc v1alpha1.NodeCache) bool { return nc.Name == node })
	if i < 0 {
		return nil
	}
	return &v.NodeCaches[i]
}

// revStatus and revSpec are the pod's revision in its node's NodeCache, nil when it is not listed or was not read.
func (v *view) revStatus(node string) *v1alpha1.NodeRevisionStatus {
	nc := v.nodeCache(node)
	if nc == nil {
		return nil
	}
	i := slices.IndexFunc(nc.Status.Revisions, func(r v1alpha1.NodeRevisionStatus) bool { return r.Name == v.revision })
	if i < 0 {
		return nil
	}
	return &nc.Status.Revisions[i]
}

func (v *view) revSpec(node string) *v1alpha1.NodeRevision {
	nc := v.nodeCache(node)
	if nc == nil {
		return nil
	}
	i := slices.IndexFunc(nc.Spec.Revisions, func(r v1alpha1.NodeRevision) bool { return r.Name == v.revision })
	if i < 0 {
		return nil
	}
	return &nc.Spec.Revisions[i]
}

func (v *view) revEvidence(node string) []string {
	rs := v.revStatus(node)
	if rs == nil {
		return nil
	}
	s := fmt.Sprintf("NodeCache %s: revision %s %s, %s on disk", node, rs.Name, rs.Phase, gb(rs.Bytes))
	if v.Cache != nil && v.Cache.Status.TotalBytes > 0 {
		s += " of " + gb(v.Cache.Status.TotalBytes)
	}
	if rs.Phase == v1alpha1.PhaseReady {
		s += fmt.Sprintf(", %s in RAM now", gb(rs.ResidentBytes))
		if rs.VerifiedAt != nil {
			s += ", verified " + rs.VerifiedAt.UTC().Format(time.RFC3339)
		}
		if rs.FetchSeconds > 0 {
			s += fmt.Sprintf(" after a fetch of %ds", rs.FetchSeconds)
		}
	}
	if rs.Message != "" {
		s += ": " + rs.Message
	}
	return []string{s}
}

func (v *view) containerStatus(name string) *corev1.ContainerStatus {
	i := slices.IndexFunc(v.Pod.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool { return s.Name == name })
	if i < 0 {
		return nil
	}
	return &v.Pod.Status.ContainerStatuses[i]
}

func (v *view) containerSpec(name string) *corev1.Container {
	i := slices.IndexFunc(v.Pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == name })
	if i < 0 {
		return nil
	}
	return &v.Pod.Spec.Containers[i]
}

// started reports whether any container of the pod has started, and so whether its volumes are mounted.
func (v *view) started() bool {
	return slices.ContainsFunc(slices.Concat(v.Pod.Status.InitContainerStatuses, v.Pod.Status.ContainerStatuses),
		func(s corev1.ContainerStatus) bool { return s.State.Running != nil || s.State.Terminated != nil })
}

func (v *view) podCondition(t corev1.PodConditionType) *corev1.PodCondition {
	i := slices.IndexFunc(v.Pod.Status.Conditions, func(c corev1.PodCondition) bool { return c.Type == t })
	if i < 0 {
		return nil
	}
	return &v.Pod.Status.Conditions[i]
}

// scheduledAt is when the pod was bound to its node, or its creation when that is not recorded.
func (v *view) scheduledAt() time.Time {
	if c := v.podCondition(corev1.PodScheduled); c != nil && c.Status == corev1.ConditionTrue {
		return c.LastTransitionTime.Time
	}
	return v.Pod.CreationTimestamp.Time
}

func (v *view) since(t time.Time) time.Duration { return max(v.Now.Sub(t), 0) }

// compileResult is what the controller recorded of the pod's compile cache volume, as the reason of the gate's
// condition, lowercased as the results are named in the API.
func (v *view) compileResult() (string, string, bool) {
	c := v.podCondition(v1alpha1.CompileCacheGate)
	if c == nil || c.Status != corev1.ConditionTrue {
		return "", "", false
	}
	return strings.ToLower(c.Reason), c.Message, true
}

func (v *view) gated() bool {
	return slices.ContainsFunc(v.Pod.Spec.ReadinessGates, func(g corev1.PodReadinessGate) bool {
		return g.ConditionType == v1alpha1.CompileCacheGate
	})
}

func (v *view) hasCompileVolume() bool { return compilekey.Volume(&v.Pod) != nil }

// latest is the most recent of the pod's events that keep accepts.
func latest(events []corev1.Event, keep func(corev1.Event) bool) *corev1.Event {
	var out *corev1.Event
	for i, e := range events {
		if keep(e) && (out == nil || !eventTime(e).Before(eventTime(*out))) {
			out = &events[i]
		}
	}
	return out
}

func reason(r ...string) func(corev1.Event) bool {
	return func(e corev1.Event) bool { return slices.Contains(r, e.Reason) }
}

func ofContainer(c string, r ...string) func(corev1.Event) bool {
	return func(e corev1.Event) bool {
		return slices.Contains(r, e.Reason) && e.InvolvedObject.FieldPath == "spec.containers{"+c+"}"
	}
}

func eventTime(e corev1.Event) time.Time {
	for _, t := range []time.Time{e.LastTimestamp.Time, e.EventTime.Time, e.FirstTimestamp.Time} {
		if !t.IsZero() {
			return t
		}
	}
	return e.CreationTimestamp.Time
}

// dur rounds a duration to what Kubernetes timestamps can tell, finer under a minute.
func dur(d time.Duration) string {
	if d < time.Minute {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

func gb(b int64) string { return fmt.Sprintf("%.2f GB", float64(b)/1e9) }

func rate(bps float64) string {
	if bps >= 1e9 {
		return fmt.Sprintf("%.1f GB/s", bps/1e9)
	}
	return fmt.Sprintf("%.0f MB/s", bps/1e6)
}

// relative says how long before or after ref t was.
func relative(t, ref time.Time) string {
	if t.After(ref) {
		return dur(t.Sub(ref)) + " after"
	}
	return dur(ref.Sub(t)) + " before"
}
