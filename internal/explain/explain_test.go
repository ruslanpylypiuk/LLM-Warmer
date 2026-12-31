package explain

import (
	"bytes"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func at(sec float64) metav1.Time { return metav1.NewTime(t0.Add(secs(sec))) }

func secs(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

const rev = "hf-c30245698e321974"

// plainPod is a vLLM pod without a model, created at t0.
func plainPod() corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "vllm-0", CreationTimestamp: at(0)},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai:v0.35.0"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
}

// modelPod is plainPod as the webhook gives it the model of ModelCache qwen.
func modelPod() corev1.Pod {
	p := plainPod()
	p.Annotations = map[string]string{v1alpha1.CacheAnnotation: "qwen"}
	p.Labels = map[string]string{v1alpha1.RevisionLabel: rev}
	p.Spec.Volumes = []corev1.Volume{{Name: "modelwarm-model", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
		Driver: v1alpha1.CSIDriver, ReadOnly: ptr.To(true), VolumeAttributes: map[string]string{v1alpha1.CSIRevisionAttribute: rev}}}}}
	return p
}

// ready makes p Ready on gpu1, scheduled at 0 s, its container started at 2 s, with the timeline of the given phases.
func ready(p corev1.Pod, phases map[coldstart.Phase]float64) (corev1.Pod, *coldstart.Timeline) {
	p.Spec.NodeName = "gpu1"
	p.Status.Phase = corev1.PodRunning
	tl := &coldstart.Timeline{Pod: p.Namespace + "/" + p.Name, Node: "gpu1", Container: "vllm", Created: t0}
	for _, ph := range coldstart.Phases {
		if s, ok := phases[ph]; ok {
			tl.Phases = append(tl.Phases, coldstart.PhaseDuration{Phase: ph, Duration: secs(s), Source: "test: " + string(ph)})
			tl.Total += secs(s)
		}
	}
	tl.Ready = t0.Add(tl.Total)
	p.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(0)},
		{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(tl.Ready)},
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "vllm", Ready: true,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(2)}}}}
	return p, tl
}

// warmStart is arm j of docs/baseline.md: a vLLM start with its weights in RAM, 105 s.
var warmStart = map[coldstart.Phase]float64{
	coldstart.PhaseScheduling: 0, coldstart.PhaseImagePull: 0, coldstart.PhasePodSetup: 2, coldstart.PhaseRuntimeImport: 24.7,
	coldstart.PhaseWeightLoad: 1.7, coldstart.PhaseCompile: 22.3, coldstart.PhaseEngineInit: 23.5, coldstart.PhaseEngineOther: 28.3,
	coldstart.PhaseReadyWait: 1.4,
}

func with(base map[coldstart.Phase]float64, p coldstart.Phase, s float64) map[coldstart.Phase]float64 {
	out := map[coldstart.Phase]float64{}
	for k, v := range base {
		out[k] = v
	}
	out[p] = s
	return out
}

func cache(mutate ...func(*v1alpha1.ModelCache)) *v1alpha1.ModelCache {
	mc := &v1alpha1.ModelCache{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "qwen"},
		Spec: v1alpha1.ModelCacheSpec{Placement: v1alpha1.Placement{NodeSelector: map[string]string{"gpu": "a10g"}},
			Rollout: v1alpha1.Rollout{MaxConcurrentNodes: 4}, Warm: v1alpha1.WarmOnMount, CompileCache: v1alpha1.CompileCacheCapture},
		Status: v1alpha1.ModelCacheStatus{ResolvedRevision: rev, TotalBytes: 15.24e9,
			Nodes: v1alpha1.NodeCounts{Desired: 1, Ready: 1}, Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready", Message: "1 of 1 nodes ready"},
				{Type: "CompileCache", Status: metav1.ConditionTrue, Reason: "Enabled"},
			}},
	}
	for _, m := range mutate {
		m(mc)
	}
	return mc
}

func nodeCache(node string, phase v1alpha1.RevisionPhase, bytes int64, msg string) v1alpha1.NodeCache {
	return v1alpha1.NodeCache{
		ObjectMeta: metav1.ObjectMeta{Name: node},
		Spec:       v1alpha1.NodeCacheSpec{Revisions: []v1alpha1.NodeRevision{{Name: rev, Warm: v1alpha1.WarmOnMount}}},
		Status: v1alpha1.NodeCacheStatus{CapacityBytes: 100e9, FreeBytes: 50e9,
			Revisions: []v1alpha1.NodeRevisionStatus{{Name: rev, Phase: phase, Bytes: bytes, Message: msg}}},
	}
}

func event(reason, msg string, sec float64) corev1.Event {
	return corev1.Event{Reason: reason, Message: msg, Count: 1, LastTimestamp: at(sec),
		InvolvedObject: corev1.ObjectReference{FieldPath: "spec.containers{vllm}"}}
}

func withCondition(p corev1.Pod, c corev1.PodCondition) corev1.Pod {
	p.Status.Conditions = append(p.Status.Conditions, c)
	return p
}

// want is what a case expects of the bottleneck: its phase and cost, and words that its why and next must hold.
type want struct {
	phase           string
	cost            float64
	what, why, next string
	evidence        string
	findings        int
	noFindings      bool
}

func check(t *testing.T, f Facts, w want) Explanation {
	t.Helper()
	if f.Now.IsZero() {
		f.Now = t0.Add(10 * time.Minute)
	}
	e := Explain(f)
	var out bytes.Buffer
	e.WriteText(&out)
	t.Log("\n" + out.String())
	if w.noFindings {
		if len(e.Findings) != 0 {
			t.Errorf("findings %+v, want none\n%s", e.Findings, out.String())
		}
		return e
	}
	if len(e.Findings) == 0 {
		t.Fatalf("no findings, want one about %s\n%s", w.phase, out.String())
	}
	b := e.Findings[0]
	if b.Phase != w.phase || (w.cost != 0 && b.Cost != secs(w.cost)) {
		t.Errorf("bottleneck %s for %s, want %s for %s\n%s", b.Phase, b.Cost, w.phase, secs(w.cost), out.String())
	}
	if !strings.Contains(b.What, w.what) {
		t.Errorf("what %q, want it to say %q", b.What, w.what)
	}
	if !strings.Contains(b.Why, w.why) {
		t.Errorf("why %q, want it to say %q", b.Why, w.why)
	}
	if !strings.Contains(b.Next, w.next) {
		t.Errorf("next %q, want it to say %q", b.Next, w.next)
	}
	if w.evidence != "" && !strings.Contains(strings.Join(b.Evidence, "\n"), w.evidence) {
		t.Errorf("evidence %q, want %q", b.Evidence, w.evidence)
	}
	if w.findings != 0 && len(e.Findings) != w.findings {
		t.Errorf("%d findings, want %d\n%s", len(e.Findings), w.findings, out.String())
	}
	return e
}

func TestReadyPods(t *testing.T) {
	slowLoad := with(warmStart, coldstart.PhaseWeightLoad, 45.3)
	pullDigest := "docker.io/vllm/vllm-openai@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name  string
		facts func() Facts
		want  want
	}{
		// Arm k: a warm start from a compile cache tree. Qwen2.5 still traces for 14.4 s on a hit.
		{"a warm start has nothing to change", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseCompile, 14.4))
			p = withCondition(p, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: "Hit"})
			return Facts{Pod: p, Timeline: tl, Cache: cache()}
		}, want{noFindings: true}},

		{"weights from disk with warm None", func() Facts {
			p, tl := ready(modelPod(), slowLoad)
			nc := nodeCache("gpu1", v1alpha1.PhaseReady, 15.24e9, "")
			nc.Spec.Revisions[0].Warm = v1alpha1.WarmNone
			return Facts{Pod: p, Timeline: tl, Cache: cache(func(mc *v1alpha1.ModelCache) { mc.Spec.Warm = v1alpha1.WarmNone }),
				NodeCaches: []v1alpha1.NodeCache{nc}}
		}, want{phase: "weight-load", cost: 45.3, what: "15.24 GB at 336 MB/s", why: "warm: None", next: `"spec":{"warm":"OnMount"}`}},

		// A cache with warm None shares the node's entry with one that asks for OnMount: the node warms it.
		{"another cache's OnMount warms the revision", func() Facts {
			p, tl := ready(modelPod(), slowLoad)
			warmed := corev1.Event{Reason: "Warmed", LastTimestamp: at(50),
				Message: "Read 15.24 GB of revision " + rev + " into the page cache in 45.0s, 46s after the mount; 15.24 GB of 15.24 GB resident"}
			return Facts{Pod: p, Timeline: tl, Cache: cache(func(mc *v1alpha1.ModelCache) { mc.Spec.Warm = v1alpha1.WarmNone }),
				NodeCaches: []v1alpha1.NodeCache{nodeCache("gpu1", v1alpha1.PhaseReady, 15.24e9, "")}, NodeEvents: []corev1.Event{warmed}}
		}, want{phase: "weight-load", why: "likely the warm had not finished", next: "faster store disk", evidence: "event Warmed"}},

		{"a warm that failed", func() Facts {
			p, tl := ready(modelPod(), slowLoad)
			failed := corev1.Event{Reason: "WarmFailed", LastTimestamp: at(30), Message: "Revision " + rev + ": DeadlineExceeded"}
			return Facts{Pod: p, Timeline: tl, Cache: cache(), NodeEvents: []corev1.Event{failed}}
		}, want{phase: "weight-load", why: "failed, so the engine read the weights from disk", next: "warms again"}},

		{"a warm from before the pod tells nothing about its mount", func() Facts {
			p, tl := ready(modelPod(), slowLoad)
			old := corev1.Event{Reason: "Warmed", LastTimestamp: at(-600), Message: "Read 15.24 GB of revision " + rev + " ..."}
			return Facts{Pod: p, Timeline: tl, Cache: cache(), NodeEvents: []corev1.Event{old}}
		}, want{phase: "weight-load", why: "unknown"}},

		{"a slow load and nothing readable to say why", func() Facts {
			p, tl := ready(modelPod(), slowLoad)
			return Facts{Pod: p, Timeline: tl, Unread: []string{"ModelCache team-a/qwen not read: forbidden"}}
		}, want{phase: "weight-load", why: "unknown: neither the ModelCache nor the node's NodeCache was read"}},

		{"a large model loaded from RAM is not slow", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseWeightLoad, 15))
			return Facts{Pod: p, Timeline: tl, Cache: cache(func(mc *v1alpha1.ModelCache) {
				mc.Status.TotalBytes = 140e9
				mc.Spec.CompileCache = v1alpha1.CompileCacheNone
			})}
		}, want{phase: "compile", why: "compileCache: None"}},

		{"a pod without a model that loads from disk", func() Facts {
			p, tl := ready(plainPod(), slowLoad)
			return Facts{Pod: p, Timeline: tl}
		}, want{phase: "weight-load", why: "likely from disk or the network", next: "warm: OnMount", findings: 2}},

		// Arm j: the same start without the compile cache, which took 15 s off it in arm k.
		{"compile with the compile cache off", func() Facts {
			p, tl := ready(modelPod(), warmStart)
			return Facts{Pod: p, Timeline: tl, Cache: cache(func(mc *v1alpha1.ModelCache) { mc.Spec.CompileCache = v1alpha1.CompileCacheNone })}
		}, want{phase: "compile", cost: 22.3, why: "compileCache: None", next: `"spec":{"compileCache":"Capture"}`, findings: 1}},

		{"compile cache hit leaves nothing to change", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseCompile, 40))
			p = withCondition(p, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: "Hit"})
			return Facts{Pod: p, Timeline: tl, Cache: cache()}
		}, want{noFindings: true}},

		{"the first pod of a key on a node captures", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseCompile, 40))
			p = withCondition(p, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: "Captured"})
			return Facts{Pod: p, Timeline: tl, Cache: cache()}
		}, want{phase: "compile", why: "empty compile cache", next: "nothing to change"}},

		{"a pod that cannot be captured", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseCompile, 40))
			p = withCondition(p, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: "Skipped",
				Message: "the engine container's image holds no digest"})
			return Facts{Pod: p, Timeline: tl, Cache: cache()}
		}, want{phase: "compile", why: "holds no digest", next: "pinned by digest"}},

		{"a capture the agent refused", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseCompile, 40))
			p = withCondition(p, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: "Refused",
				Message: "AgentRefused: refused: no non-empty file other than *.lock under vllm/torch_compile_cache or vllm/modelinfos or triton"})
			return Facts{Pod: p, Timeline: tl, Cache: cache()}
		}, want{phase: "compile", why: "The controller says: AgentRefused", next: "VLLM_CACHE_ROOT"}},

		{"a capture without an answer", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseCompile, 40))
			p = withCondition(p, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: "Timeout"})
			return Facts{Pod: p, Timeline: tl, Cache: cache()}
		}, want{phase: "compile", why: "captureTimeout", next: "kubectl get nodecache gpu1"}},

		{"compile without ModelWarm", func() Facts {
			p, tl := ready(plainPod(), with(warmStart, coldstart.PhaseCompile, 40))
			return Facts{Pod: p, Timeline: tl}
		}, want{phase: "compile", why: "keeps no compile cache", next: "quickstart 11"}},

		{"an image pull without ModelWarm", func() Facts {
			p, tl := ready(plainPod(), with(warmStart, coldstart.PhaseImagePull, 251))
			return Facts{Pod: p, Timeline: tl}
		}, want{phase: "image-pull", cost: 251, why: "not on node gpu1", next: "pre-pull"}},

		{"an image pull of a cache that lists no images", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseImagePull, 251))
			p.Status.ContainerStatuses[0].ImageID = pullDigest
			return Facts{Pod: p, Timeline: tl, Cache: cache()}
		}, want{phase: "image-pull", why: "lists no images", next: `"spec":{"images":["` + pullDigest + `"]}`}},

		{"an image pull of a cache that lists another image", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseImagePull, 251))
			p.Status.ContainerStatuses[0].ImageID = pullDigest
			return Facts{Pod: p, Timeline: tl, Cache: cache(func(mc *v1alpha1.ModelCache) { mc.Spec.Images = []v1alpha1.ImageRef{"sidecar@sha256:aa"} })}
		}, want{phase: "image-pull", why: "lists other images", next: `"spec":{"images":["sidecar@sha256:aa","` + pullDigest + `"]}`}},

		{"an image pull of a cache whose image list is full", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseImagePull, 251))
			p.Status.ContainerStatuses[0].ImageID = pullDigest
			return Facts{Pod: p, Timeline: tl, Cache: cache(func(mc *v1alpha1.ModelCache) {
				mc.Spec.Images = []v1alpha1.ImageRef{"sidecar@sha256:aa", "sidecar@sha256:bb"}
			})}
		}, want{phase: "image-pull", why: "lists other images", next: "the most it can"}},

		{"an image pull with image warming off", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseImagePull, 251))
			return Facts{Pod: p, Timeline: tl, Cache: cache(func(mc *v1alpha1.ModelCache) {
				mc.Spec.Images = []v1alpha1.ImageRef{v1alpha1.ImageRef(pullDigest)}
				mc.Status.Conditions = append(mc.Status.Conditions, metav1.Condition{Type: "Images", Status: metav1.ConditionFalse,
					Reason: "Disabled", Message: "the operator has not turned image warming on"})
			})}
		}, want{phase: "image-pull", why: "not turned image warming on", next: "imageWarm.enabled"}},

		{"an image the node failed to pull ahead", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseImagePull, 251))
			p.Status.ContainerStatuses[0].ImageID = pullDigest
			nc := nodeCache("gpu1", v1alpha1.PhaseReady, 15.24e9, "")
			nc.Status.Images = []v1alpha1.NodeImageStatus{{Ref: v1alpha1.ImageRef(pullDigest), Phase: v1alpha1.ImageFailed, Message: "ErrImagePull: unauthorized"}}
			return Facts{Pod: p, Timeline: tl, NodeCaches: []v1alpha1.NodeCache{nc},
				Cache: cache(func(mc *v1alpha1.ModelCache) { mc.Spec.Images = []v1alpha1.ImageRef{v1alpha1.ImageRef(pullDigest)} })}
		}, want{phase: "image-pull", why: "pull of it failed: ErrImagePull: unauthorized", next: "pull secret"}},

		{"a wait for the warming taint", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseScheduling, 141))
			nc := nodeCache("gpu1", v1alpha1.PhaseReady, 15.24e9, "")
			nc.Status.Revisions[0].VerifiedAt = ptr.To(at(140))
			return Facts{Pod: p, Timeline: tl, Cache: cache(), NodeCaches: []v1alpha1.NodeCache{nc},
				Events: []corev1.Event{event("FailedScheduling", "0/3 nodes are available: 1 Insufficient nvidia.com/gpu, 1 node(s) "+
					"didn't match Pod's node affinity/selector, 1 node(s) had untolerated taint(s).", 1)}}
		}, want{phase: "scheduling", cost: 141, why: "Likely the warming taint", next: "nothing to change", evidence: "verified 1s before"}},

		{"a taint wait where ModelWarm could not be read", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseScheduling, 141))
			return Facts{Pod: p, Timeline: tl, Unread: []string{"ModelWarm is not installed"},
				Events: []corev1.Event{event("FailedScheduling", "0/1 nodes are available: 1 node(s) had untolerated taint(s).", 1)}}
		}, want{phase: "scheduling", why: "does not name the taint", next: "tolerate the taint"}},

		{"a taint wait on a node that held the model long before", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseScheduling, 141))
			nc := nodeCache("gpu1", v1alpha1.PhaseReady, 15.24e9, "")
			nc.Status.Revisions[0].VerifiedAt = ptr.To(at(-3600))
			return Facts{Pod: p, Timeline: tl, Cache: cache(), NodeCaches: []v1alpha1.NodeCache{nc},
				Events: []corev1.Event{event("FailedScheduling", "0/1 nodes are available: 1 node(s) had untolerated taint(s).", 1)}}
		}, want{phase: "scheduling", why: "does not name the taint", next: "tolerate the taint"}},

		{"a scheduling wait whose events are gone", func() Facts {
			p, tl := ready(plainPod(), with(warmStart, coldstart.PhaseScheduling, 141))
			return Facts{Pod: p, Timeline: tl}
		}, want{phase: "scheduling", why: "unknown"}},

		{"a mount that waited for the fetch", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhasePodSetup, 126))
			return Facts{Pod: p, Timeline: tl, Cache: cache(), Events: []corev1.Event{event("FailedMount",
				"MountVolume.SetUp failed for volume \"modelwarm-model\" : rpc error: code = DeadlineExceeded desc = context deadline exceeded", 122)}}
		}, want{phase: "pod-setup", cost: 126, why: "the mount waited for node gpu1 to fetch", next: "wait for it to be Ready before pods use it"}},

		{"pod-setup of a restarted container", func() Facts {
			p, tl := ready(plainPod(), with(warmStart, coldstart.PhasePodSetup, 60))
			p.Status.ContainerStatuses[0].RestartCount = 1
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1}
			return Facts{Pod: p, Timeline: tl}
		}, want{phase: "pod-setup", why: "restarted once", next: "--previous"}},

		{"the engine downloaded what the pod mounts", func() Facts {
			p, tl := ready(modelPod(), with(warmStart, coldstart.PhaseModelDownload, 97.1))
			return Facts{Pod: p, Timeline: tl, Cache: cache()}
		}, want{phase: "model-download", cost: 97.1, why: "likely the engine's model argument", next: "$(MODELWARM_MODEL_PATH)"}},

		{"the engine downloaded without ModelWarm", func() Facts {
			p, tl := ready(plainPod(), with(warmStart, coldstart.PhaseModelDownload, 97.1))
			return Facts{Pod: p, Timeline: tl}
		}, want{phase: "model-download", why: "has no ModelWarm model", next: "modelwarm.io/cache"}},

		{"an engine mwctl cannot split", func() Facts {
			p, tl := ready(plainPod(), map[coldstart.Phase]float64{coldstart.PhaseScheduling: 0, coldstart.PhasePodSetup: 2, coldstart.PhaseReadyWait: 60})
			p.Spec.Containers[0].Image = "ghcr.io/example/server:1"
			return Facts{Pod: p, Timeline: tl}
		}, want{phase: "ready-wait", cost: 60, why: "found no vLLM"}},
	} {
		t.Run(tc.name, func(t *testing.T) { check(t, tc.facts(), tc.want) })
	}
}

// Ready that came 30 s after vLLM's last marker, with a probe that first runs 130 s after the start: the probe's delay
// explains 130 - 100.5 = 29.5 s of it.
func TestReadyWaitOfALateProbe(t *testing.T) {
	p, tl := ready(plainPod(), with(warmStart, coldstart.PhaseReadyWait, 30))
	p.Spec.Containers[0].ReadinessProbe = &corev1.Probe{InitialDelaySeconds: 130, PeriodSeconds: 10}
	e := Explain(Facts{Now: t0.Add(time.Hour), Pod: p, Timeline: tl})
	i := indexOf(e, "ready-wait")
	if i < 0 {
		t.Fatalf("no ready-wait finding in %+v", e.Findings)
	}
	if f := e.Findings[i]; !strings.Contains(f.Why, "initialDelaySeconds") || !strings.Contains(f.Why, "29.5s after the engine's last marker") ||
		!strings.Contains(f.Next, "periodSeconds: 1") {
		t.Errorf("finding %+v, want the probe's initial delay, 29.5 s past the engine's start", f)
	}
}

func indexOf(e Explanation, phase string) int {
	for i, f := range e.Findings {
		if f.Phase == phase {
			return i
		}
	}
	return -1
}

// Every rule that fires is reported by its cost, the largest first, and no more than four.
func TestFindingsAreOrderedByCostAndCapped(t *testing.T) {
	p, tl := ready(plainPod(), map[coldstart.Phase]float64{
		coldstart.PhaseScheduling: 20, coldstart.PhaseImagePull: 251, coldstart.PhasePodSetup: 30, coldstart.PhaseModelDownload: 97,
		coldstart.PhaseWeightLoad: 45, coldstart.PhaseCompile: 22, coldstart.PhaseReadyWait: 1,
	})
	e := Explain(Facts{Now: t0.Add(time.Hour), Pod: p, Timeline: tl})
	var got []string
	for _, f := range e.Findings {
		got = append(got, f.Phase)
	}
	if want := "image-pull model-download weight-load pod-setup"; strings.Join(got, " ") != want {
		t.Errorf("findings %q, want %q", got, want)
	}
}

func TestPodsThatAreNotReady(t *testing.T) {
	now := t0.Add(10 * time.Minute)
	unschedulable := func(p corev1.Pod, msg string) corev1.Pod {
		return withCondition(p, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: msg})
	}
	// creating is p bound to gpu1 at 5 s, with its containers not started.
	creating := func(p corev1.Pod) corev1.Pod {
		p.Spec.NodeName = "gpu1"
		p = withCondition(p, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(5)})
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "vllm",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}
		return p
	}
	notPlaced := event("FailedMount", "MountVolume.SetUp failed for volume \"modelwarm-model\" : rpc error: code = FailedPrecondition desc = "+
		"revision "+rev+" is not placed on node gpu1: see the ModelCache's status", 590)
	otherVolume := event("FailedMount", "MountVolume.SetUp failed for volume \"data\" : rpc error: code = DeadlineExceeded desc = context deadline exceeded", 590)
	notComplete := event("FailedMount", "MountVolume.SetUp failed for volume \"modelwarm-model\" : rpc error: code = DeadlineExceeded desc = context deadline exceeded", 590)
	for _, tc := range []struct {
		name  string
		facts Facts
		want  want
	}{
		{"no GPU free, without ModelWarm", Facts{Pod: unschedulable(plainPod(), "0/3 nodes are available: 3 Insufficient nvidia.com/gpu.")},
			want{phase: "scheduling", cost: 600, why: "3 Insufficient nvidia.com/gpu", next: "free the resource"}},

		{"no node matches the cache", Facts{Pod: unschedulable(modelPod(), "0/3 nodes are available: 3 node(s) didn't match Pod's node affinity/selector."),
			Cache: cache(func(mc *v1alpha1.ModelCache) {
				mc.Status.Nodes = v1alpha1.NodeCounts{}
				mc.Status.Conditions[0] = metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "NoNodes", Message: "no node matches"}
			})},
			want{phase: "scheduling", why: "NoNodes", next: "placement.nodeSelector gpu=a10g, or", evidence: "Ready=False NoNodes"}},

		{"the only node warms", Facts{Pod: unschedulable(modelPod(), "0/3 nodes are available: 1 node(s) had untolerated taint(s), 2 node(s) didn't match Pod's node affinity/selector."),
			Cache: cache(func(mc *v1alpha1.ModelCache) { mc.Status.Nodes = v1alpha1.NodeCounts{Desired: 1, Fetching: 1} }),
			Nodes: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "gpu2"},
				Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: WarmingTaint, Effect: corev1.TaintEffectNoSchedule}}}}},
			NodeCaches: []v1alpha1.NodeCache{nodeCache("gpu2", v1alpha1.PhaseFetching, 8.1e9, "")}},
			want{phase: "scheduling", why: "Node gpu2, which the cache selects, keeps the warming taint", next: "kubectl get nodecache gpu2",
				evidence: "revision " + rev + " Fetching, 8.10 GB on disk of 15.24 GB"}},

		{"a node without room", Facts{Pod: creating(modelPod()), Events: []corev1.Event{notPlaced},
			Cache: cache(func(mc *v1alpha1.ModelCache) {
				mc.Status.Nodes = v1alpha1.NodeCounts{NoRoom: 1}
				mc.Status.Conditions[0] = metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "NoRoom"}
			}),
			NodeCaches: []v1alpha1.NodeCache{{ObjectMeta: metav1.ObjectMeta{Name: "gpu1"}, Status: v1alpha1.NodeCacheStatus{CapacityBytes: 100e9, FreeBytes: 9e9}}}},
			want{phase: "pod-setup", cost: 595, why: "likely no room", next: "free disk on the node", evidence: "9.00 GB free of 100.00 GB"}},

		{"the wave has not reached the node", Facts{Pod: creating(modelPod()), Events: []corev1.Event{notPlaced},
			Cache: cache(func(mc *v1alpha1.ModelCache) {
				mc.Spec.Rollout.MaxConcurrentNodes = 2
				mc.Status.Nodes = v1alpha1.NodeCounts{Desired: 5, Fetching: 2}
			})},
			want{phase: "pod-setup", why: "likely the wave: 2 nodes fetch it", next: "rollout.maxConcurrentNodes"}},

		{"a node that fetches", Facts{Pod: creating(modelPod()), Events: []corev1.Event{notComplete}, Cache: cache(),
			NodeCaches: []v1alpha1.NodeCache{nodeCache("gpu1", v1alpha1.PhaseFetching, 4e9, "")}},
			want{phase: "pod-setup", why: "waits for node gpu1 to fetch", next: "wait: the pod starts when the fetch ends", evidence: "4.00 GB on disk"}},

		{"a node without disk for the fetch", Facts{Pod: creating(modelPod()), Events: []corev1.Event{notComplete}, Cache: cache(),
			NodeCaches: []v1alpha1.NodeCache{nodeCache("gpu1", v1alpha1.PhaseFailed, 0, "waiting for disk space: needs 15.24 GB above the floor")}},
			want{phase: "pod-setup", why: "does not fetch revision", next: "agent.diskFloorPercent"}},

		{"a fetch that failed", Facts{Pod: creating(modelPod()), Events: []corev1.Event{notComplete}, Cache: cache(),
			NodeCaches: []v1alpha1.NodeCache{nodeCache("gpu1", v1alpha1.PhaseFailed, 1e9, "origin: 429 Too Many Requests")}},
			want{phase: "pod-setup", why: "failed: origin: 429 Too Many Requests", next: "retries"}},

		{"a refused mount", Facts{Pod: creating(modelPod()), Events: []corev1.Event{event("FailedMount", "MountVolume.SetUp failed for volume \"modelwarm-model\" : "+
			"rpc error: code = PermissionDenied desc = namespace team-a may not mount revision "+rev+" on node gpu1", 590)},
			Cache: cache(func(mc *v1alpha1.ModelCache) {
				mc.Status.Conditions = append(mc.Status.Conditions, metav1.Condition{Type: "Resolved", Status: metav1.ConditionFalse, Reason: "Unauthorized", Message: "401"})
			})},
			want{phase: "pod-setup", why: "Unauthorized", next: "describe modelcache qwen"}},

		{"another volume that times out, without ModelWarm", Facts{Pod: creating(plainPod()), Events: []corev1.Event{otherVolume}},
			want{phase: "pod-setup", why: "a volume did not mount", next: "describe pod vllm-0"}},

		{"another volume that times out, beside a model", Facts{Pod: creating(modelPod()), Events: []corev1.Event{otherVolume}, Cache: cache()},
			want{phase: "pod-setup", why: "a volume did not mount", next: "describe pod vllm-0"}},

		{"a mount that failed before the pull is over", Facts{Pod: creating(plainPod()), Events: []corev1.Event{
			event("FailedMount", "MountVolume.SetUp failed for volume \"cfg\" : configmap \"cfg\" not found", 10),
			event("Pulling", "Pulling image \"vllm/vllm-openai:v0.35.0\"", 300)}},
			want{phase: "image-pull", cost: 300, why: "not on node gpu1", next: "pre-pull", findings: 1}},

		{"an image that cannot be pulled", Facts{Pod: func() corev1.Pod {
			p := creating(plainPod())
			p.Status.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image \"vllm/vllm-openai:v0.35.0\""}
			return p
		}(), Events: []corev1.Event{event("Pulling", "Pulling image", 500), event("Failed", "Error: ErrImagePull", 501)}},
			want{phase: "container", why: "Back-off pulling image", next: "imagePullSecrets", findings: 1}},

		{"an engine that is still starting", Facts{Pod: func() corev1.Pod {
			p := creating(plainPod())
			p.Status.Phase = corev1.PodRunning
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(540)}}
			return p
		}(), Events: []corev1.Event{event("Unhealthy", "Readiness probe failed: connection refused", 590)}},
			want{phase: "running", cost: 60, why: "readiness probe fails", next: "once the pod is Ready"}},

		{"a pod held at the compile cache gate", Facts{Pod: func() corev1.Pod {
			p := creating(modelPod())
			p.Status.Phase = corev1.PodRunning
			p.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: v1alpha1.CompileCacheGate}}
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(100)}}
			return withCondition(p, corev1.PodCondition{Type: corev1.ContainersReady, Status: corev1.ConditionTrue, LastTransitionTime: at(200)})
		}(), Cache: cache()},
			want{phase: "ready-wait", cost: 400, why: "likely no ModelWarm controller replica runs", next: "modelwarm-controller"}},

		{"a pod just created", Facts{Pod: creating(plainPod())}, want{noFindings: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.facts.Now = now
			check(t, tc.facts, tc.want)
		})
	}
}

func TestTextOfANormalStart(t *testing.T) {
	p, tl := ready(plainPod(), with(warmStart, coldstart.PhaseCompile, 9))
	var out bytes.Buffer
	Explain(Facts{Now: t0.Add(time.Hour), Pod: p, Timeline: tl}).WriteText(&out)
	for _, s := range []string{
		"pod team-a/vllm-0 on gpu1: Ready 1m31s after it was created",
		"largest phase: engine-other 28.3s (31%), the engine's start that its log does not break down; then runtime-import 24.7s, engine-init 23.5s",
		"Nothing found worth changing",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("text lacks %q:\n%s", s, out.String())
		}
	}
}
