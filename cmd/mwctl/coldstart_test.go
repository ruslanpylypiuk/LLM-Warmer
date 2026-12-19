package main

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func at(sec float64) metav1.Time {
	return metav1.NewTime(t0.Add(time.Duration(sec * float64(time.Second))))
}

// The engine of vllm-0 ran from 10 s until it crashed at 50 s, started again at 70 s, and was Ready at 130 s.
func TestColdstartOfARestartedPodReadsTheRunThatBecameReady(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "vllm-0", UID: "u1", CreationTimestamp: at(0)},
		Spec:       corev1.PodSpec{NodeName: "gpu1", Containers: []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai:v0.35.0"}}},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(2)},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: at(130)},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "vllm", RestartCount: 1,
				State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(70)}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: at(10), FinishedAt: at(50), ExitCode: 1}},
			}},
		},
	}
	logs := map[bool]string{
		true:  "2026-12-14T10:00:20Z INFO vLLM API server version 0.35.0\n2026-12-14T10:00:49Z ERROR CUDA out of memory\n",
		false: "2026-12-14T10:01:20Z INFO vLLM API server version 0.35.0\n2026-12-14T10:01:50Z INFO Loading weights took 20.00 seconds\n",
	}
	cs := kubefake.NewClientset(pod)
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		opts := a.(clienttesting.GenericAction).GetValue().(*corev1.PodLogOptions)
		return true, &runtime.Unknown{Raw: []byte(logs[opts.Previous])}, nil
	})

	in, err := input(t.Context(), cs, "team-a", "vllm-0", "", "auto")
	if err != nil {
		t.Fatal(err)
	}
	tl, err := coldstart.Build(in)
	if err != nil {
		t.Fatal(err)
	}
	got := map[coldstart.Phase]time.Duration{}
	for _, p := range tl.Phases {
		got[p.Phase] += p.Duration
	}
	for p, d := range map[coldstart.Phase]time.Duration{
		coldstart.PhaseRuntimeImport: 10 * time.Second,
		coldstart.PhaseWeightLoad:    20 * time.Second,
		coldstart.PhaseReadyWait:     20 * time.Second,
	} {
		if got[p] != d {
			t.Errorf("%s = %s, want %s", p, got[p], d)
		}
	}
	if notes := strings.Join(tl.Notes, "; "); !strings.Contains(notes, "restarted") || strings.Contains(notes, "no markers") {
		t.Errorf("notes %q, want one that the container restarted", notes)
	}
}
