// Package collect reads from the API server what a cold-start timeline needs besides the pod itself.
package collect

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
)

// maxLogBytes is how much of a log is read, from its beginning. The kubelet serves only the current log file and by
// default rotates it at 10 MiB, so there is rarely more.
const maxLogBytes = 10 << 20

// Events lists the events about pod.
func Events(ctx context.Context, cs kubernetes.Interface, pod *corev1.Pod) ([]corev1.Event, error) {
	events, err := cs.CoreV1().Events(pod.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("involvedObject.uid", string(pod.UID)).String(),
	})
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	return events.Items, nil
}

// Logs reads the log of the container's first run, which holds the cold start, until the pod was Ready. After a restart
// that is the previous one.
func Logs(ctx context.Context, cs kubernetes.Interface, pod *corev1.Pod, container string) ([]coldstart.LogLine, error) {
	until, ok := coldstart.ReadyAt(pod)
	if !ok {
		return nil, fmt.Errorf("pod %s is not Ready yet", pod.Name)
	}
	previous := false
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == container && s.RestartCount > 0 {
			previous = true
		}
	}
	stream, err := cs.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container: container, Timestamps: true, Previous: previous, LimitBytes: ptr.To[int64](maxLogBytes),
	}).Stream(ctx)
	if err != nil {
		return nil, fmt.Errorf("logs: %w", err)
	}
	defer stream.Close()
	lines, err := coldstart.ParseLogs(stream, until)
	if err != nil {
		return nil, fmt.Errorf("logs: %w", err)
	}
	return lines, nil
}
