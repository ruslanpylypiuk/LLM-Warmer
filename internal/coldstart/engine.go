package coldstart

import (
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// Engine finds engine-internal phases in container logs.
type Engine interface {
	Name() string
	Spans(logs []LogLine, started, ready time.Time) []Span
}

// Span is time an engine phase took that no higher-priority marker already covers.
type Span struct {
	Phase    Phase
	Duration time.Duration
	At       time.Time // the log line that reported it, which is where the interval ends
	Marker   string
}

// Marker is a log line that reports how long a phase took ("... took 12.3 seconds").
// The interval is [line time - duration, line time].
type Marker struct {
	Name  string
	Phase Phase
	Re    *regexp.Regexp // first submatch is the duration in seconds
}

// MarkerEngine assigns time to phases in table order: an earlier marker wins any overlap,
// so a nested report ("init engine took X", which includes compile) only gets its remainder.
type MarkerEngine struct {
	EngineName string
	Markers    []Marker
	// ImportUntilLog counts container start -> first log line as runtime-import: the interpreter and
	// framework imports, which read the image from disk before the engine can print anything.
	ImportUntilLog bool
}

func (e MarkerEngine) Name() string { return e.EngineName }

type interval struct{ from, to time.Time }

// Spans reads the lines from started until the end of Ready's second, and ends every span by ready, so that none
// overlaps ready-wait.
func (e MarkerEngine) Spans(logs []LogLine, started, ready time.Time) []Span {
	until := readyBy(ready)
	var covered []interval
	var spans []Span
	if e.ImportUntilLog {
		for _, l := range logs {
			if l.Time.Before(started) {
				continue
			}
			if !l.Time.Before(until) {
				break
			}
			at := minTime(l.Time, ready)
			if d := at.Sub(started); d > 0 {
				covered = append(covered, interval{started, at})
				spans = append(spans, Span{Phase: PhaseRuntimeImport, Duration: d, At: at, Marker: "first log line"})
			}
			break
		}
	}
	for _, m := range e.Markers {
		for _, l := range logs {
			if l.Time.Before(started) || !l.Time.Before(until) {
				continue
			}
			sub := m.Re.FindStringSubmatch(l.Text)
			if sub == nil {
				continue
			}
			d, ok := parseSeconds(sub[1])
			if !ok {
				continue
			}
			at := minTime(l.Time, ready)
			iv := interval{from: maxTime(l.Time.Add(-d), started), to: at}
			free := uncovered(iv, covered)
			covered = append(covered, iv)
			if free > 0 {
				spans = append(spans, Span{Phase: m.Phase, Duration: free, At: at, Marker: m.Name})
			}
		}
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].At.Before(spans[j].At) })
	return mergeSamePhase(spans)
}

// uncovered returns how much of iv no interval in covered overlaps.
func uncovered(iv interval, covered []interval) time.Duration {
	parts := []interval{iv}
	for _, c := range covered {
		var next []interval
		for _, p := range parts {
			if c.to.Compare(p.from) <= 0 || c.from.Compare(p.to) >= 0 {
				next = append(next, p)
				continue
			}
			if c.from.After(p.from) {
				next = append(next, interval{p.from, c.from})
			}
			if c.to.Before(p.to) {
				next = append(next, interval{c.to, p.to})
			}
		}
		parts = next
	}
	var total time.Duration
	for _, p := range parts {
		total += p.to.Sub(p.from)
	}
	return total
}

func mergeSamePhase(spans []Span) []Span {
	var out []Span
	for _, s := range spans {
		if n := len(out); n > 0 && out[n-1].Phase == s.Phase {
			out[n-1].Duration += s.Duration
			out[n-1].At = s.At
			out[n-1].Marker += ", " + s.Marker
			continue
		}
		out = append(out, s)
	}
	return out
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// VLLM matches vLLM V1 startup logs. Validated against real logs in testdata/; update both together.
// Order is priority: "model loading" includes download, "init engine" includes compile and graphs.
var VLLM = MarkerEngine{
	EngineName:     "vllm",
	ImportUntilLog: true,
	Markers: []Marker{
		{"weights download", PhaseModelDownload, regexp.MustCompile(`Time spent downloading weights for .*?: ([0-9.]+) seconds`)},
		{"loading weights", PhaseWeightLoad, regexp.MustCompile(`Loading weights took ([0-9.]+) seconds`)},
		{"initializing model", PhaseEngineInit, regexp.MustCompile(`Initializing model took ([0-9.]+) seconds`)},
		{"model loading", PhaseWeightLoad, regexp.MustCompile(`Model loading took [0-9.]+ GiB (?:memory )?and ([0-9.]+) seconds`)},
		{"torch.compile", PhaseCompile, regexp.MustCompile(`torch\.compile (?:takes|and initial profiling/warmup run together took) ([0-9.]+) s in total`)},
		{"cuda graphs", PhaseEngineInit, regexp.MustCompile(`Graph capturing finished in ([0-9.]+) secs`)},
		{"init engine", PhaseEngineInit, regexp.MustCompile(`init engine \(profile, create kv cache, warmup model\) took ([0-9.]+) (?:s|seconds)\b`)},
	},
}

var Engines = map[string]Engine{"vllm": VLLM}

// PickEngine returns the container to trace and the parser of its log, by image name. An empty container picks the first
// one that runs a known engine, so an injected sidecar is passed over, or else the first one. The engine is nil when the
// container's is not known.
func PickEngine(pod *corev1.Pod, container string) (string, Engine) {
	for _, c := range pod.Spec.Containers {
		if container != "" && c.Name != container {
			continue
		}
		for name, e := range Engines {
			if strings.Contains(c.Image, name) {
				return c.Name, e
			}
		}
	}
	if container == "" && len(pod.Spec.Containers) > 0 {
		container = pod.Spec.Containers[0].Name
	}
	return container, nil
}
