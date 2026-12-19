// Package coldstart turns a pod's Kubernetes status, events and container logs into a cold-start breakdown.
//
// The breakdown is a sequence of phases between pod creation and the Ready condition. Kubernetes
// timestamps (conditions, container state, events) have one-second resolution; image pull time and
// engine phases come from durations printed in messages and logs, which are finer.
package coldstart

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

type Phase string

const (
	PhaseScheduling    Phase = "scheduling"     // created -> PodScheduled
	PhaseImagePull     Phase = "image-pull"     // from the kubelet's "Successfully pulled ... in Xs" event
	PhaseInit          Phase = "init"           // init containers
	PhasePodSetup      Phase = "pod-setup"      // volume mounts, also waiting for the model, sandbox, container create: the rest before start
	PhaseRuntimeImport Phase = "runtime-import" // container start -> first log line (interpreter and framework imports)
	PhaseModelDownload Phase = "model-download" // engine log
	PhaseWeightLoad    Phase = "weight-load"    // engine log
	PhaseCompile       Phase = "compile"        // engine log
	PhaseEngineInit    Phase = "engine-init"    // engine log: profiling, KV cache, CUDA graphs
	PhaseEngineOther   Phase = "engine-other"   // container start -> last engine marker, not covered above
	PhaseReadyWait     Phase = "ready-wait"     // last engine marker (or start) -> Ready condition
)

// MarkerPhases are the phases an engine's log markers tell. Only when a Timeline has one of them did the log tell how the
// engine started: an engine phase it lacks then took no time.
var MarkerPhases = []Phase{PhaseModelDownload, PhaseWeightLoad, PhaseCompile, PhaseEngineInit}

// EnginePhases are the phases an engine's log tells: runtime-import by its first line, which any log has, and the
// MarkerPhases.
var EnginePhases = append([]Phase{PhaseRuntimeImport}, MarkerPhases...)

// Phases is every phase, in the order they happen.
var Phases = []Phase{PhaseScheduling, PhaseImagePull, PhaseInit, PhasePodSetup, PhaseRuntimeImport, PhaseModelDownload,
	PhaseWeightLoad, PhaseCompile, PhaseEngineInit, PhaseEngineOther, PhaseReadyWait}

type PhaseDuration struct {
	Phase    Phase         `json:"phase"`
	Duration time.Duration `json:"duration"`
	Source   string        `json:"source"`
}

type Timeline struct {
	Pod       string          `json:"pod"`
	Node      string          `json:"node"`
	Container string          `json:"container"`
	Created   time.Time       `json:"created"`
	Ready     time.Time       `json:"ready"`
	Total     time.Duration   `json:"total"`
	Phases    []PhaseDuration `json:"phases"`
	Notes     []string        `json:"notes,omitempty"`
}

// LogLine is one container log line with the kubelet timestamp (kubectl logs --timestamps).
type LogLine struct {
	Time time.Time
	Text string
}

// maxLine is the longest line kept whole. Markers are short; an engine can log a whole request in one line.
const maxLine = 64 << 10

// ParseLogs reads log lines as "kubectl logs --timestamps" prints them: "<RFC3339Nano> <text>", up to the first one
// that cannot be from before ready. It skips lines without a timestamp, and the rest of a line past maxLine.
func ParseLogs(r io.Reader, ready time.Time) ([]LogLine, error) {
	until := readyBy(ready)
	var out []LogLine
	br := bufio.NewReaderSize(r, maxLine)
	for {
		line, more, err := br.ReadLine()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		ts, text, ok := strings.Cut(string(line), " ")
		for more && err == nil {
			_, more, err = br.ReadLine()
		}
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			continue
		}
		if !t.Before(until) {
			return out, nil
		}
		out = append(out, LogLine{Time: t, Text: text})
	}
}

// readyBy is the end of the second ready is in. The Ready condition's time is cut to the second, so a log line up to
// then may be from before the pod was Ready.
func readyBy(ready time.Time) time.Time { return ready.Truncate(time.Second).Add(time.Second) }

// ReadyAt is when pod became Ready, if it is.
func ReadyAt(pod *corev1.Pod) (time.Time, bool) { return conditionTime(*pod, corev1.PodReady) }

type Input struct {
	Pod       corev1.Pod
	Events    []corev1.Event
	Container string // empty: the first container
	Logs      []LogLine
	Engine    Engine // nil: no engine phases
}

// Build computes the timeline. It needs a pod that reached Ready; everything else is optional.
func Build(in Input) (Timeline, error) {
	pod := in.Pod
	container := in.Container
	if container == "" {
		if len(pod.Spec.Containers) == 0 {
			return Timeline{}, fmt.Errorf("pod %s has no containers", pod.Name)
		}
		container = pod.Spec.Containers[0].Name
	}
	tl := Timeline{
		Pod:       pod.Namespace + "/" + pod.Name,
		Node:      pod.Spec.NodeName,
		Container: container,
		Created:   pod.CreationTimestamp.Time,
	}

	ready, ok := conditionTime(pod, corev1.PodReady)
	if !ok {
		return tl, fmt.Errorf("pod %s is not Ready yet", tl.Pod)
	}
	tl.Ready = ready
	tl.Total = max(ready.Sub(tl.Created), 0) // the API server and the node have different clocks

	scheduled, ok := conditionTime(pod, corev1.PodScheduled)
	if !ok {
		scheduled = tl.Created
		tl.Notes = append(tl.Notes, "no PodScheduled condition; scheduling counted as 0")
	}

	started, ok := containerStarted(pod, container)
	if !ok {
		return tl, fmt.Errorf("container %q has no running state with a start time", container)
	}

	pull, pullSrc := imagePull(in.Events, container)
	initDur := initContainers(pod)

	add := func(p Phase, d time.Duration, src string) {
		tl.Phases = append(tl.Phases, PhaseDuration{Phase: p, Duration: max(d, 0), Source: src})
	}
	add(PhaseScheduling, scheduled.Sub(tl.Created), "condition PodScheduled")
	add(PhaseImagePull, pull, pullSrc)
	add(PhaseInit, initDur, "initContainerStatuses")
	add(PhasePodSetup, started.Sub(scheduled)-pull-initDur, "remainder until container start")

	lastMarker := started
	if in.Engine != nil {
		spans := in.Engine.Spans(in.Logs, started, ready)
		var covered time.Duration
		for _, s := range spans {
			add(s.Phase, s.Duration, in.Engine.Name()+" log: "+s.Marker)
			covered += s.Duration
			if s.At.After(lastMarker) {
				lastMarker = s.At
			}
		}
		add(PhaseEngineOther, lastMarker.Sub(started)-covered, "remainder until last engine marker")
		if !slices.ContainsFunc(spans, func(s Span) bool { return slices.Contains(MarkerPhases, s.Phase) }) {
			tl.Notes = append(tl.Notes, "engine "+in.Engine.Name()+": no markers found in logs")
		}
	}
	add(PhaseReadyWait, ready.Sub(lastMarker), "until condition Ready")

	var sum time.Duration
	for _, p := range tl.Phases {
		sum += p.Duration
	}
	if diff := (tl.Total - sum).Abs(); diff > time.Second {
		tl.Notes = append(tl.Notes, fmt.Sprintf("phases sum to %s, total is %s: phases overlap", sum.Round(time.Millisecond), tl.Total))
	}
	return tl, nil
}

func conditionTime(pod corev1.Pod, t corev1.PodConditionType) (time.Time, bool) {
	for _, c := range pod.Status.Conditions {
		if c.Type == t && c.Status == corev1.ConditionTrue {
			return c.LastTransitionTime.Time, true
		}
	}
	return time.Time{}, false
}

func containerStarted(pod corev1.Pod, name string) (time.Time, bool) {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != name {
			continue
		}
		if cs.State.Running != nil {
			return cs.State.Running.StartedAt.Time, true
		}
		// Restarted containers: the first start is what a cold start measures.
		if cs.LastTerminationState.Terminated != nil {
			return cs.LastTerminationState.Terminated.StartedAt.Time, true
		}
	}
	return time.Time{}, false
}

func initContainers(pod corev1.Pod) time.Duration {
	var first, last time.Time
	for _, cs := range pod.Status.InitContainerStatuses {
		t := cs.State.Terminated
		if t == nil {
			continue
		}
		if first.IsZero() || t.StartedAt.Time.Before(first) {
			first = t.StartedAt.Time
		}
		if t.FinishedAt.Time.After(last) {
			last = t.FinishedAt.Time
		}
	}
	if first.IsZero() {
		return 0
	}
	return last.Sub(first)
}

var pulledIn = regexp.MustCompile(`Successfully pulled image .* in ([0-9.]+(?:ms|s|m[0-9.]+s|h[0-9.]+m[0-9.]+s))`)

// imagePull reads the kubelet's Pulled event for the container. Its message carries the pull
// duration with sub-second precision; the event timestamps only have one-second resolution.
func imagePull(events []corev1.Event, container string) (time.Duration, string) {
	fieldPath := "spec.containers{" + container + "}"
	for _, e := range events {
		if e.Reason != "Pulled" || e.InvolvedObject.FieldPath != fieldPath {
			continue
		}
		if strings.Contains(e.Message, "already present on machine") {
			return 0, "event Pulled: image already present"
		}
		if m := pulledIn.FindStringSubmatch(e.Message); m != nil {
			if d, err := time.ParseDuration(m[1]); err == nil {
				return d, "event Pulled: " + m[1]
			}
		}
	}
	return 0, "no Pulled event (events expire after 1h)"
}

func parseSeconds(s string) (time.Duration, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(f * float64(time.Second)), true
}
