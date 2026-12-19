package collect

import (
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func at(sec float64) metav1.Time {
	return metav1.NewTime(t0.Add(time.Duration(sec * float64(time.Second))))
}

// pod was Ready at 100 s, in its container's second run.
func pod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "vllm-0", UID: "u1"},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: at(100)}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "vllm", RestartCount: 1, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(40)}},
			}},
		},
	}
}

// logServer serves the current and the previous run's log of a container, and records how each read asked for it.
type logServer struct {
	current, previous string
	err               error
	reads             []corev1.PodLogOptions
}

func (s *logServer) clientset(objs ...runtime.Object) *kubefake.Clientset {
	cs := kubefake.NewClientset(objs...)
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		opts := a.(clienttesting.GenericAction).GetValue().(*corev1.PodLogOptions)
		s.reads = append(s.reads, *opts)
		log := s.current
		if opts.Previous {
			log = s.previous
		}
		return true, &runtime.Unknown{Raw: []byte(log)}, s.err
	})
	return cs
}

func TestLogsAreTheCurrentRunUntilTheEndOfReadysSecond(t *testing.T) {
	s := &logServer{
		previous: "2026-12-14T10:00:10Z crashed run\n",
		current: "no timestamp\n2026-12-14T10:00:50Z first\n2026-12-14T10:01:40Z at Ready\n" +
			"2026-12-14T10:01:40.999Z still in Ready's second\n2026-12-14T10:01:41Z serving\n2026-12-14T10:01:42Z request\n",
	}
	lines, err := Logs(t.Context(), s.clientset(), pod(), "vllm")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range lines {
		got = append(got, l.Text)
	}
	if want := []string{"first", "at Ready", "still in Ready's second"}; !slices.Equal(got, want) {
		t.Errorf("lines %q, want %q", got, want)
	}
	if len(lines) > 0 && !lines[0].Time.Equal(at(50).Time) {
		t.Errorf("first line at %s, want %s", lines[0].Time, at(50).Time)
	}
	if len(s.reads) != 1 || s.reads[0].Container != "vllm" || !s.reads[0].Timestamps ||
		s.reads[0].LimitBytes == nil || *s.reads[0].LimitBytes != maxLogBytes {
		t.Errorf("log reads %+v, want one with timestamps of vllm, at most %d bytes", s.reads, maxLogBytes)
	}
}

func TestLogsFail(t *testing.T) {
	notReady := pod()
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	s := &logServer{current: "2026-12-14T10:00:50Z first\n"}
	if _, err := Logs(t.Context(), s.clientset(), notReady, "vllm"); err == nil || len(s.reads) != 0 {
		t.Errorf("a pod that is not Ready: %v after %d reads, want an error before any", err, len(s.reads))
	}
	s.err = errors.New("kubelet timeout")
	if _, err := Logs(t.Context(), s.clientset(), pod(), "vllm"); err == nil {
		t.Error("a failed read returned no error")
	}
}

func TestEventsAreThePods(t *testing.T) {
	pulled := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "pulled"}, Reason: "Pulled",
		InvolvedObject: corev1.ObjectReference{UID: "u1"}}
	cs := kubefake.NewClientset(pulled)
	var selectors []string
	cs.PrependReactor("list", "events", func(a clienttesting.Action) (bool, runtime.Object, error) {
		selectors = append(selectors, a.(clienttesting.ListAction).GetListRestrictions().Fields.String())
		return false, nil, nil
	})
	events, err := Events(t.Context(), cs, pod())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Name != "pulled" {
		t.Errorf("events %v, want pulled", events)
	}
	// The API server filters by the selector; the fake clientset does not.
	if !slices.Equal(selectors, []string{"involvedObject.uid=u1"}) {
		t.Errorf("listed with field selectors %q, want the pod's uid", selectors)
	}

	cs.PrependReactor("list", "events", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	if _, err := Events(t.Context(), cs, pod()); err == nil {
		t.Error("a failed list returned no error")
	}
}
