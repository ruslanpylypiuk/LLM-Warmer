package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/explain"
)

// fakeAPI serves objects by path: a value to encode as JSON, a string as plain text, or an HTTP status. A status 404
// is a resource the server does not serve, and a path it has no entry for is an object that does not exist. It records
// each request.
type fakeAPI struct {
	mu       sync.Mutex
	objects  map[string]any
	requests []string
}

func (s *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	v, ok := s.objects[r.URL.Path]
	s.mu.Unlock()
	status := func(code int, reason metav1.StatusReason, details *metav1.StatusDetails) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(&metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
			Status: metav1.StatusFailure, Reason: reason, Code: int32(code), Details: details, Message: r.URL.Path + ": " + string(reason)})
	}
	switch x := v.(type) {
	case nil:
		if !ok {
			status(http.StatusNotFound, metav1.StatusReasonNotFound, &metav1.StatusDetails{Name: path.Base(r.URL.Path)})
		}
	case int:
		reason := metav1.StatusReasonForbidden
		if x == http.StatusNotFound {
			reason = metav1.StatusReasonNotFound
		}
		status(x, reason, nil)
	case string:
		fmt.Fprint(w, x)
	default:
		writeJSON(w, x)
	}
}

func (s *fakeAPI) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

const (
	podPath        = "/api/v1/namespaces/team-a/pods/vllm-0"
	podEvents      = "/api/v1/namespaces/team-a/events"
	nodeEvents     = "/api/v1/namespaces/default/events"
	modelCachePath = "/apis/modelwarm.io/v1alpha1/namespaces/team-a/modelcaches/qwen"
	nodeCachePath  = "/apis/modelwarm.io/v1alpha1/nodecaches/gpu1"
)

// diskPod is a pod of ModelCache qwen on gpu1 that started at 2 s, imported vLLM until 10 s, loaded its weights for
// 45.3 s until 56 s, and was Ready at 57 s.
func diskPod() *corev1.Pod {
	p := readyPod()
	p.Annotations = map[string]string{v1alpha1.CacheAnnotation: "qwen"}
	p.Labels = map[string]string{v1alpha1.RevisionLabel: "hf-c30245698e321974"}
	p.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(0)},
		{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: at(57)},
	}
	p.Status.ContainerStatuses[0].State.Running.StartedAt = at(2)
	return p
}

func qwen(warm v1alpha1.WarmPolicy) *v1alpha1.ModelCache {
	return &v1alpha1.ModelCache{
		TypeMeta:   metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: "ModelCache"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "qwen"},
		Spec:       v1alpha1.ModelCacheSpec{Warm: warm, CompileCache: v1alpha1.CompileCacheNone},
		Status:     v1alpha1.ModelCacheStatus{ResolvedRevision: "hf-c30245698e321974", TotalBytes: 15.24e9},
	}
}

func diskCluster(t *testing.T, override map[string]any) *fakeAPI {
	t.Helper()
	api := &fakeAPI{objects: map[string]any{
		podPath:          diskPod(),
		podEvents:        &corev1.EventList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EventList"}},
		nodeEvents:       &corev1.EventList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EventList"}},
		podPath + "/log": "2026-12-14T10:00:10Z INFO vLLM API server version 0.35.0\n2026-12-14T10:00:56Z INFO Loading weights took 45.30 seconds\n",
		modelCachePath:   qwen(v1alpha1.WarmNone),
		nodeCachePath: &v1alpha1.NodeCache{TypeMeta: metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: "NodeCache"},
			ObjectMeta: metav1.ObjectMeta{Name: "gpu1"},
			Spec:       v1alpha1.NodeCacheSpec{Revisions: []v1alpha1.NodeRevision{{Name: "hf-c30245698e321974", Warm: v1alpha1.WarmNone}}}},
	}}
	for k, v := range override {
		api.objects[k] = v
	}
	serve(t, api)
	return api
}

func TestExplainNamesTheBottleneckAndReadsOnly(t *testing.T) {
	api := diskCluster(t, nil)
	var out bytes.Buffer
	if err := runExplain([]string{"pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"pod team-a/vllm-0 on gpu1: Ready 57s after it was created",
		"largest phase: weight-load 45.3s (79%), loading the weights",
		"bottleneck: the engine loaded the weights for 45.3s: 15.24 GB at 336 MB/s, slower than from RAM",
		"evidence: vllm log: loading weights",
		`next:     kubectl -n team-a patch modelcache qwen --type=merge -p '{"spec":{"warm":"OnMount"}}'`,
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "note:") {
		t.Errorf("notes, with every read allowed:\n%s", out.String())
	}
	for _, r := range api.asked() {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("explain wrote to the cluster: %s", r)
		}
	}
}

func TestExplainJSON(t *testing.T) {
	diskCluster(t, nil)
	var out bytes.Buffer
	if err := runExplain([]string{"-n", "team-a", "-o", "json", "pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	var e explain.Explanation
	if err := json.Unmarshal(out.Bytes(), &e); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	if !e.Ready || len(e.Findings) == 0 || e.Findings[0].Phase != "weight-load" || e.Findings[0].Cost.Seconds() != 45.3 {
		t.Errorf("explanation %+v, want weight-load's 45.3 s first", e)
	}
}

// A tenant who may read their pods but no ModelWarm object still gets what the pod tells, and notes of what they may
// not read.
func TestExplainWithoutTheRightToReadModelWarm(t *testing.T) {
	diskCluster(t, map[string]any{modelCachePath: http.StatusForbidden, nodeCachePath: http.StatusForbidden, nodeEvents: http.StatusForbidden})
	var out bytes.Buffer
	if err := runExplain([]string{"pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"bottleneck: the engine loaded the weights for 45.3s",
		"why:      unknown: neither the ModelCache nor the node's NodeCache was read",
		"note: ModelCache team-a/qwen not read: ",
		"note: NodeCache gpu1 not read: ",
		"note: the events of NodeCache gpu1 not read: ",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out.String())
		}
	}
}

func TestExplainWithoutTheRightToReadEventsOrLogs(t *testing.T) {
	diskCluster(t, map[string]any{podEvents: http.StatusForbidden, podPath + "/log": http.StatusForbidden})
	var out bytes.Buffer
	if err := runExplain([]string{"pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"note: the pod's events not read: ", "note: the engine's log not read: ", "which mwctl could not split"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out.String())
		}
	}
}

func TestExplainWithoutModelWarmInstalled(t *testing.T) {
	diskCluster(t, map[string]any{modelCachePath: http.StatusNotFound, nodeCachePath: http.StatusNotFound})
	var out bytes.Buffer
	if err := runExplain([]string{"pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(out.String(), "ModelWarm is not installed"); got != 1 {
		t.Errorf("%d notes that ModelWarm is not installed, want 1:\n%s", got, out.String())
	}
}

func TestExplainOfACacheThatDoesNotExist(t *testing.T) {
	api := diskCluster(t, nil)
	delete(api.objects, modelCachePath)
	var out bytes.Buffer
	if err := runExplain([]string{"pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "note: ModelCache team-a/qwen does not exist") {
		t.Errorf("output lacks the missing cache:\n%s", out.String())
	}
}

// A pod that uses no model is explained from its own status: explain asks for no ModelWarm object.
func TestExplainOfAPendingPodWithoutAModel(t *testing.T) {
	pending := readyPod()
	pending.Spec.NodeName = ""
	pending.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
		Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes are available: 3 Insufficient nvidia.com/gpu."}}}
	api := diskCluster(t, map[string]any{podPath: pending})
	var out bytes.Buffer
	if err := runExplain([]string{"pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"Pending, not scheduled", "bottleneck: the pod has waited", "3 Insufficient nvidia.com/gpu", "next:     free the resource"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("output lacks %q:\n%s", s, out.String())
		}
	}
	for _, r := range api.asked() {
		if strings.Contains(r, "modelwarm.io") || strings.HasSuffix(r, "/log") {
			t.Errorf("asked for %s", r)
		}
	}
}

func TestExplainArguments(t *testing.T) {
	api := diskCluster(t, nil)
	for _, args := range [][]string{{}, {"vllm-0"}, {"-o", "yaml", "pod/vllm-0"}, {"pod/vllm-0", "pod/vllm-1"}} {
		if err := runExplain(args, &bytes.Buffer{}); err == nil {
			t.Errorf("explain %q: no error", args)
		}
	}
	if got := api.asked(); len(got) != 0 {
		t.Errorf("asked the API server for %q before the arguments were checked", got)
	}
	if err := runExplain([]string{"-n", "team-b", "pod/vllm-0"}, &bytes.Buffer{}); err == nil {
		t.Error("explained vllm-0 in team-b, where there is none")
	}
}
