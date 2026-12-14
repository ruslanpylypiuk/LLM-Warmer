package coldstart

import (
	"bufio"
	"os"
	"strings"
	"testing"
	"time"
)

func loadLog(t *testing.T, path string) []LogLine {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []LogLine
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		ts, text, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		tm, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			continue
		}
		out = append(out, LogLine{Time: tm, Text: text})
	}
	return out
}

// A real vLLM v0.35.0 cold start on an A10G: Qwen2.5-7B-Instruct downloaded from Hugging Face,
// page cache dropped first. Container start and Ready come from the pod status of the same run.
func TestVLLM035RealLog(t *testing.T) {
	logs := loadLog(t, "testdata/vllm-0.35.0-hf-download.log")
	started := time.Date(2026, 12, 14, 14, 23, 1, 0, time.UTC)
	ready := time.Date(2026, 12, 14, 14, 28, 37, 0, time.UTC)

	got := map[Phase]time.Duration{}
	var covered, lastAt = time.Duration(0), started
	for _, s := range VLLM.Spans(logs, started, ready) {
		got[s.Phase] += s.Duration
		covered += s.Duration
		if s.At.After(lastAt) {
			lastAt = s.At
		}
	}
	approx := func(p Phase, want time.Duration) {
		t.Helper()
		if d := got[p] - want; d.Abs() > 500*time.Millisecond {
			t.Errorf("%s = %s, want about %s", p, got[p].Round(time.Millisecond), want)
		}
	}
	approx(PhaseRuntimeImport, 121677*time.Millisecond) // 14:23:01 -> first line 14:25:02.677
	approx(PhaseModelDownload, 96245*time.Millisecond)  // "Time spent downloading weights ... 96.244740 seconds"
	approx(PhaseCompile, 30410*time.Millisecond)        // "torch.compile and initial profiling/warmup run together took 30.41 s"
	for _, p := range []Phase{PhaseWeightLoad, PhaseEngineInit} {
		if got[p] <= 0 {
			t.Errorf("%s not found", p)
		}
	}
	// The markers must explain most of the engine's startup, not leave it in engine-other.
	if other := lastAt.Sub(started) - covered; other > 45*time.Second {
		t.Errorf("unexplained engine time %s, want under 45s", other.Round(time.Millisecond))
	}
	t.Logf("phases: %v, unexplained %s", got, (lastAt.Sub(started) - covered).Round(time.Millisecond))
}
