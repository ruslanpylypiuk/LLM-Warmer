package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
)

// apiServer serves the pod vllm-0 in team-a, its events and its log, and records the paths it was asked for.
type apiServer struct {
	mu    sync.Mutex
	paths []string
}

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.paths = append(s.paths, r.URL.Path)
	s.mu.Unlock()
	switch r.URL.Path {
	case "/api/v1/namespaces/team-a/pods/vllm-0":
		writeJSON(w, readyPod())
	case "/api/v1/namespaces/team-a/events":
		writeJSON(w, &corev1.EventList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EventList"}})
	case "/api/v1/namespaces/team-a/pods/vllm-0/log":
		fmt.Fprint(w, "2026-12-14T10:00:20Z INFO vLLM API server version 0.35.0\n2026-12-14T10:00:50Z INFO Loading weights took 20.00 seconds\n")
	default:
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusFailure,
			Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound, Message: r.URL.Path + " not found"})
	}
}

func (s *apiServer) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.paths)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// readyPod started its engine at 10 s and was Ready at 130 s.
func readyPod() *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "vllm-0", UID: "u1", CreationTimestamp: at(0)},
		Spec:       corev1.PodSpec{NodeName: "gpu1", Containers: []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai:v0.35.0"}}},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(2)},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: at(130)},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "vllm", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(10)}},
			}},
		},
	}
}

// cluster starts the API server and points $KUBECONFIG at it, with team-a as the context's namespace.
func cluster(t *testing.T) *apiServer {
	t.Helper()
	api := &apiServer{}
	serve(t, api)
	return api
}

// serve starts api and points $KUBECONFIG at it, with team-a as the context's namespace.
func serve(t *testing.T, api http.Handler) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	kubeconfig := filepath.Join(t.TempDir(), "config")
	cfg := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: %q}}]
users: [{name: test, user: {}}]
contexts: [{name: test, context: {cluster: test, user: test, namespace: team-a}}]
current-context: test
`, srv.URL)
	if err := os.WriteFile(kubeconfig, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kubeconfig)
}

func phases(tl coldstart.Timeline) map[coldstart.Phase]time.Duration {
	got := map[coldstart.Phase]time.Duration{}
	for _, p := range tl.Phases {
		got[p.Phase] += p.Duration
	}
	return got
}

// Without -n, mwctl reads the pod in the kubeconfig context's namespace, as kubectl does.
func TestColdstartJSONOfAPodInTheContextNamespace(t *testing.T) {
	cluster(t)
	var out bytes.Buffer
	if err := runColdstart([]string{"-o", "json", "pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	var tl coldstart.Timeline
	if err := json.Unmarshal(out.Bytes(), &tl); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	if tl.Total != 130*time.Second || tl.Container != "vllm" {
		t.Errorf("total %s, container %q; want 2m10s and vllm", tl.Total, tl.Container)
	}
	got := phases(tl)
	for p, d := range map[coldstart.Phase]time.Duration{
		coldstart.PhaseRuntimeImport: 10 * time.Second,
		coldstart.PhaseWeightLoad:    20 * time.Second,
		coldstart.PhaseReadyWait:     80 * time.Second,
	} {
		if got[p] != d {
			t.Errorf("%s = %s, want %s", p, got[p], d)
		}
	}
}

func TestColdstartNamespaceFlagWinsOverTheContext(t *testing.T) {
	api := cluster(t)
	if err := runColdstart([]string{"-n", "team-b", "pod/vllm-0"}, &bytes.Buffer{}); err == nil {
		t.Error("found vllm-0 in team-b, where there is none")
	}
	if got := api.asked(); !slices.Contains(got, "/api/v1/namespaces/team-b/pods/vllm-0") {
		t.Errorf("asked for %q, want the pod in team-b", got)
	}
}

// --engine none splits the start without the engine's log, and so needs no right to read it.
func TestColdstartWithoutAnEngineReadsNoLog(t *testing.T) {
	api := cluster(t)
	var out bytes.Buffer
	if err := runColdstart([]string{"--engine", "none", "-o", "json", "pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, p := range api.asked() {
		if strings.HasSuffix(p, "/log") {
			t.Errorf("read the log at %s", p)
		}
	}
	var tl coldstart.Timeline
	if err := json.Unmarshal(out.Bytes(), &tl); err != nil {
		t.Fatal(err)
	}
	if d := phases(tl)[coldstart.PhaseWeightLoad]; d != 0 {
		t.Errorf("weight-load = %s without the engine's log, want none", d)
	}
}

func TestColdstartTable(t *testing.T) {
	cluster(t)
	var out bytes.Buffer
	if err := runColdstart([]string{"pod/vllm-0"}, &out); err != nil {
		t.Fatal(err)
	}
	rows := map[string][]string{}
	for line := range strings.Lines(out.String()) {
		if f := strings.Fields(line); len(f) >= 3 {
			rows[f[0]] = f[1:]
		}
	}
	for phase, want := range map[string][]string{
		"weight-load": {"20s", "15.4%"},
		"ready-wait":  {"1m20s", "61.5%"},
	} {
		if got := rows[phase]; !slices.Equal(got[:min(len(got), 2)], want) {
			t.Errorf("row %s = %q, want duration and share %q\n%s", phase, got, want, out.String())
		}
	}
}

func TestColdstartNeedsExactlyOnePod(t *testing.T) {
	api := cluster(t)
	for _, args := range [][]string{{}, {"vllm-0"}, {"deploy/vllm"}, {"pod/vllm-0", "pod/vllm-1"}} {
		if err := runColdstart(args, &bytes.Buffer{}); err == nil {
			t.Errorf("coldstart %q: no error", args)
		}
	}
	if got := api.asked(); len(got) != 0 {
		t.Errorf("asked the API server for %q before the arguments were checked", got)
	}
}
