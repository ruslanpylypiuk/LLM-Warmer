package explain

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
)

// about says in a few words what each phase is.
var about = map[coldstart.Phase]string{
	coldstart.PhaseScheduling:    "waiting for a node",
	coldstart.PhaseImagePull:     "pulling the container image",
	coldstart.PhaseInit:          "the init containers",
	coldstart.PhasePodSetup:      "mounting volumes, which includes any wait for the model, and creating the container",
	coldstart.PhaseRuntimeImport: "the engine's imports, read from the image",
	coldstart.PhaseModelDownload: "the engine downloading the weights",
	coldstart.PhaseWeightLoad:    "loading the weights",
	coldstart.PhaseCompile:       "the engine's compile",
	coldstart.PhaseEngineInit:    "the engine's setup: profiling, KV cache and CUDA graphs",
	coldstart.PhaseEngineOther:   "the engine's start that its log does not break down",
	coldstart.PhaseReadyWait:     "until the Ready condition",
}

// WriteText prints e for a person: the state and largest phases, then each finding, the bottleneck first.
func (e Explanation) WriteText(w io.Writer) {
	head := "pod " + e.Pod
	if e.Node != "" {
		head += " on " + e.Node
	}
	if e.State == "Ready" && len(e.Phases) > 0 {
		fmt.Fprintf(w, "%s: Ready %s after it was created\n", head, dur(e.Elapsed))
	} else {
		fmt.Fprintf(w, "%s: %s, %s since it was created\n", head, e.State, dur(e.Elapsed))
	}
	if largest := byDuration(e.Phases); len(largest) > 0 {
		p := largest[0]
		fmt.Fprintf(w, "largest phase: %s %s (%.0f%%), %s", p.Phase, dur(p.Duration), share(p.Duration, e.Elapsed), about[p.Phase])
		for i, q := range largest[1:min(len(largest), 3)] {
			sep := ", "
			if i == 0 {
				sep = "; then "
			}
			fmt.Fprintf(w, "%s%s %s", sep, q.Phase, dur(q.Duration))
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w)
	switch {
	case len(e.Findings) == 0 && len(e.Phases) > 0:
		fmt.Fprint(w, "Nothing found worth changing: no phase is slower than in a normal start. mwctl coldstart shows every phase.\n\n")
	case len(e.Findings) == 0:
		fmt.Fprint(w, "Nothing found that holds the pod back so far.\n\n")
	}
	for i, f := range e.Findings {
		label := "bottleneck"
		if i > 0 {
			label = "also"
		}
		fmt.Fprintf(w, "%s: %s\n", label, f.What)
		fmt.Fprintf(w, "  why:      %s\n", f.Why)
		for j, ev := range f.Evidence {
			if j == 0 {
				fmt.Fprintf(w, "  evidence: %s\n", ev)
			} else {
				fmt.Fprintf(w, "            %s\n", ev)
			}
		}
		fmt.Fprintf(w, "  next:     %s\n\n", f.Next)
	}
	for _, n := range e.Notes {
		fmt.Fprintln(w, "note:", n)
	}
}

// byDuration is the time of each phase that took any, the longest first. An engine's phase can come in more than one
// stretch.
func byDuration(phases []coldstart.PhaseDuration) []coldstart.PhaseDuration {
	var out []coldstart.PhaseDuration
	for _, p := range phases {
		i := slices.IndexFunc(out, func(q coldstart.PhaseDuration) bool { return q.Phase == p.Phase })
		if i < 0 {
			out = append(out, coldstart.PhaseDuration{Phase: p.Phase})
			i = len(out) - 1
		}
		out[i].Duration += p.Duration
	}
	out = slices.DeleteFunc(out, func(p coldstart.PhaseDuration) bool { return p.Duration <= 0 })
	slices.SortStableFunc(out, func(a, b coldstart.PhaseDuration) int { return cmp.Compare(b.Duration, a.Duration) })
	return out
}

func share(d, total time.Duration) float64 {
	if total <= 0 {
		return 0
	}
	return 100 * float64(d) / float64(total)
}
