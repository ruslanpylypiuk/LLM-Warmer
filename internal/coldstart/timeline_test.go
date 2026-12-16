package coldstart

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func at(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }

func mt(sec float64) metav1.Time { return metav1.NewTime(at(sec)) }

func readyPod() corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "vllm-0", CreationTimestamp: mt(0)},
		Spec:       corev1.PodSpec{NodeName: "gpu1", Containers: []corev1.Container{{Name: "vllm"}}},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: mt(2)},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: mt(200)},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "vllm",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: mt(50)}},
			}},
		},
	}
}

func pulled(msg string) corev1.Event {
	return corev1.Event{
		Reason:         "Pulled",
		InvolvedObject: corev1.ObjectReference{FieldPath: "spec.containers{vllm}"},
		Message:        msg,
	}
}

func phases(tl Timeline) map[Phase]time.Duration {
	m := map[Phase]time.Duration{}
	for _, p := range tl.Phases {
		m[p.Phase] += p.Duration
	}
	return m
}

func TestBuildSplitsKubernetesPhasesAndSumsToTotal(t *testing.T) {
	tl, err := Build(Input{
		Pod:    readyPod(),
		Events: []corev1.Event{pulled(`Successfully pulled image "vllm/vllm-openai:v0" in 40.5s (40.5s including waiting). Image size: 1 bytes.`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := phases(tl)
	want := map[Phase]time.Duration{
		PhaseScheduling: 2 * time.Second,
		PhaseImagePull:  40500 * time.Millisecond,
		PhasePodSetup:   7500 * time.Millisecond, // 50 - 2 - 40.5
		PhaseReadyWait:  150 * time.Second,
	}
	for p, d := range want {
		if got[p] != d {
			t.Errorf("%s = %s, want %s", p, got[p], d)
		}
	}
	if tl.Total != 200*time.Second {
		t.Errorf("total = %s, want 200s", tl.Total)
	}
	var sum time.Duration
	for _, p := range tl.Phases {
		sum += p.Duration
	}
	if sum != tl.Total {
		t.Errorf("phases sum to %s, total %s", sum, tl.Total)
	}
}

func TestImageAlreadyPresentIsZeroPull(t *testing.T) {
	tl, err := Build(Input{Pod: readyPod(), Events: []corev1.Event{pulled(`Container image "x" already present on machine`)}})
	if err != nil {
		t.Fatal(err)
	}
	if d := phases(tl)[PhaseImagePull]; d != 0 {
		t.Fatalf("image-pull = %s, want 0", d)
	}
}

func TestVLLMNestedMarkersAreNotDoubleCounted(t *testing.T) {
	// First log line at 51 (1s of imports). Download 60s ends at 112; weights load 20s ends at 132; compile 30s and graphs 10s both sit
	// inside "init engine took 50s" ending at 185. Engine work is 60+20+50 = 130s.
	logs := []LogLine{
		{at(51), "INFO vLLM API server version 0.35.0"},
		{at(112), "INFO Time spent downloading weights for Qwen/Qwen2.5-7B-Instruct: 60.0 seconds"},
		{at(132), "INFO Loading weights took 20.00 seconds"},
		{at(133), "INFO Model loading took 14.2 GiB and 81.0 seconds"},
		{at(170), "INFO torch.compile takes 30.0 s in total"},
		{at(184), "INFO Graph capturing finished in 10 secs, took 0.5 GiB"},
		{at(185), "INFO init engine (profile, create kv cache, warmup model) took 50.00 seconds"},
	}
	tl, err := Build(Input{Pod: readyPod(), Logs: logs, Engine: VLLM})
	if err != nil {
		t.Fatal(err)
	}
	got := phases(tl)
	want := map[Phase]time.Duration{
		PhaseModelDownload: 60 * time.Second,
		PhaseWeightLoad:    21 * time.Second, // 20s + the 1s "model loading" adds beyond download and weights
		PhaseCompile:       30 * time.Second,
		PhaseEngineInit:    20 * time.Second, // 10s graphs + 10s of init engine not covered by compile or graphs
		PhaseRuntimeImport: 1 * time.Second,
		PhaseEngineOther:   3 * time.Second, // 135s from start to last marker minus 132s attributed
		PhaseReadyWait:     15 * time.Second,
	}
	for p, d := range want {
		if got[p] != d {
			t.Errorf("%s = %s, want %s", p, got[p], d)
		}
	}
	for _, n := range tl.Notes {
		if strings.Contains(n, "overlap") {
			t.Errorf("unexpected note: %s", n)
		}
	}
}

func TestNotReadyIsAnError(t *testing.T) {
	pod := readyPod()
	pod.Status.Conditions = pod.Status.Conditions[:1]
	if _, err := Build(Input{Pod: pod}); err == nil {
		t.Fatal("want error for a pod that is not Ready")
	}
}

func TestPickEngine(t *testing.T) {
	proxy, vllm := corev1.Container{Name: "proxy", Image: "envoy:v1"}, corev1.Container{Name: "main", Image: "docker.io/vllm/vllm-openai:v0.35.0"}
	for _, tc := range []struct {
		name, container string
		containers      []corev1.Container
		want            string
		engine          bool
	}{
		{"a sidecar listed first is passed over", "", []corev1.Container{proxy, vllm}, "main", true},
		{"the first container when no engine is known", "", []corev1.Container{{Name: "a", Image: "sglang"}, proxy}, "a", false},
		{"a named container wins", "proxy", []corev1.Container{proxy, vllm}, "proxy", false},
		{"a named container with a known engine", "main", []corev1.Container{proxy, vllm}, "main", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, e := PickEngine(&corev1.Pod{Spec: corev1.PodSpec{Containers: tc.containers}}, tc.container)
			if got != tc.want || (e != nil) != tc.engine {
				t.Errorf("container %q, engine %v; want %q, engine known %v", got, e, tc.want, tc.engine)
			}
		})
	}
}

func TestParseLogs(t *testing.T) {
	until := time.Date(2026, 12, 14, 10, 0, 5, 0, time.UTC)
	long := strings.Repeat("x", 3<<20)
	got, err := ParseLogs(strings.NewReader("no timestamp\n2026-12-14T10:00:01Z first\n2026-12-14T10:00:02Z "+long+
		"\n2026-12-14T10:00:03Z after the long line\n2026-12-14T10:00:06Z serving\n2026-12-14T10:00:07Z "+long), until)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Text != "first" || len(got[1].Text) > maxLine || got[2].Text != "after the long line" {
		t.Errorf("%d lines, want the 3 until %s, the long one cut", len(got), until)
	}
	// LimitBytes can end the log in the middle of a line.
	if got, err := ParseLogs(strings.NewReader("2026-12-14T10:00:01Z first\n2026-12-14T10:0"), until); err != nil || len(got) != 1 {
		t.Errorf("cut log: %d lines, %v; want 1", len(got), err)
	}
}

func TestTotalIsNeverNegative(t *testing.T) {
	created := time.Date(2026, 12, 14, 10, 0, 1, 0, time.UTC)
	node := metav1.NewTime(created.Add(-time.Second)) // the node's clock is behind the API server's
	tl, err := Build(Input{Pod: corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", CreationTimestamp: metav1.NewTime(created)},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c"}}},
		Status: corev1.PodStatus{
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: node}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "c", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: node}}}},
		},
	}})
	if err != nil || tl.Total != 0 {
		t.Errorf("total = %s, %v; want 0", tl.Total, err)
	}
}
