// Package compile is the compile reconciler of docs/decisions/0003-compile-cache.md. For each node it asks the agent
// to capture the compile cache volume of every pod that waits at its readiness gate, lists the trees the agent stored,
// removes entries by the four rules, and records each pod's result once, as the reason of the pod's
// modelwarm.io/compile-cache condition, which opens the gate.
package compile

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// Result is what became of one pod's compile cache volume (0003, "When a capture counts").
type Result string

const (
	// Hit: the pod started from a tree and wrote no new file.
	Hit Result = "hit"
	// Stale: the pod started from a tree and wrote new files. The tree's entry is removed.
	Stale Result = "stale"
	// Captured: the pod started empty, and its tree is now listed.
	Captured Result = "captured"
	// Miss: the pod started empty, and another pod's tree of the same key was listed first.
	Miss Result = "miss"
	// Refused: the controller or the agent refused the capture.
	Refused Result = "refused"
	// Timeout: no answer came in time.
	Timeout Result = "timeout"
	// Skipped: the pod has no gate, so it is never captured.
	Skipped Result = "skipped"
)

// Results are every Result.
var Results = []Result{Hit, Stale, Captured, Miss, Refused, Timeout, Skipped}

// Reason is the result as the reason of the pod's condition, which by convention is CamelCase.
func (r Result) Reason() string { return strings.ToUpper(string(r[:1])) + string(r[1:]) }

// Recorded returns the result the controller wrote on pod and its message, or false when it wrote none.
func Recorded(pod *corev1.Pod) (Result, string, bool) {
	for _, c := range pod.Status.Conditions {
		if c.Type == v1alpha1.CompileCacheGate && c.Status == corev1.ConditionTrue {
			return Result(strings.ToLower(c.Reason)), c.Message, true
		}
	}
	return "", "", false
}

// volumePod is what decide reads of a pod with a compile cache volume, as the API server stores it.
type volumePod struct {
	UID                             types.UID
	Namespace, Name, ServiceAccount string
	// Gated: the pod has the readiness gate. A pod without it is never captured, and its result is Skipped.
	Gated bool
	// Revision and VolumeKey are the attributes of the compile cache volume, as written at admission.
	Revision, VolumeKey string
	// Key is the pod key the controller computes from the stored pod, "" when the pod has no engine ModelWarm knows.
	Key string
	// NoCapture is why the stored pod cannot be captured, compilekey.Capturable's error, or "".
	NoCapture string
	// ReadySince is when ContainersReady last turned True. It is zero while ContainersReady is not True.
	ReadySince time.Time
	// Restarted names a container that has restarted, and Ephemeral an ephemeral container, or "".
	Restarted, Ephemeral string
	// Recorded: the pod's condition is True already. That is the one marker that its result was written.
	Recorded bool
}

// position is where a pod stands in the capture, as decide finds it.
type position int

const (
	// waiting: its containers are not ready. Nothing happens yet.
	waiting position = iota
	// unrequested: its containers are ready and nothing was asked yet. decide asks.
	unrequested
	// requested: the request is in the spec and has no answer yet. decide waits for the deadline.
	requested
	// answered: the agent answered. decide records the answer's result.
	answered
	// timedOut: the deadline passed without an answer. decide records Timeout.
	timedOut
	// closeNow: a rule forbids the capture. decide records Refused, or Skipped for a pod without its gate, at once.
	closeNow
	// done: the result is on the pod. decide drops its request.
	done
)

// record is a result to write on a pod.
type record struct {
	UID       types.UID
	Namespace string
	Name      string
	Result    Result
	Message   string
	// AfterApply: the result answers the agent, and may report an entry of this pass, so it is written only once the
	// spec is applied. A timeout or a closing rule needs no entry, so a failing apply does not hold its gate.
	AfterApply bool
}

// plan is one pass over a node: the whole of the two lists the compile reconciler owns in NodeCache.spec, the results
// to record after the spec is applied, and when to look again.
type plan struct {
	captures []v1alpha1.NodeCapture
	entries  []v1alpha1.NodeCompileCache
	records  []record
	// requeueAfter is the next deadline, 0 for none.
	requeueAfter time.Duration
}

// DefaultTimeout is how long after ContainersReady a gate waits for the agent's answer (0003, "Why 30 s").
const DefaultTimeout = 30 * time.Second

// dropDelay is how soon decide looks again after it records the result of a pod that holds a request, so the next
// pass drops the request, or leaves an answer to the next pass. The pod's or the NodeCache's update usually comes first.
const dropDelay = time.Second

// decide plans one pass over node, whose NodeCache is nc, nil when the node has none, and whose pods are pods.
//
// The pass is idempotent, and the reconciler applies its spec before it records any result. Each step leaves a state
// that the next pass reads back from the API server: an entry is added from a Done answer while the answer's request is
// still in the spec, a result is recorded while the request is still in the spec, and only a pass that finds the result
// on the pod drops the request. A crash between two steps therefore neither captures again nor records twice.
func decide(node string, nc *v1alpha1.NodeCache, pods []volumePod, timeout time.Duration, now time.Time) plan {
	var spec v1alpha1.NodeCacheSpec
	var status v1alpha1.NodeCacheStatus
	if nc != nil {
		spec, status = nc.Spec, nc.Status
	}
	requests := map[types.UID]bool{}
	for _, c := range spec.Captures {
		requests[c.PodUID] = true
	}
	answers := map[types.UID]v1alpha1.NodeCaptureStatus{}
	for _, a := range status.Captures {
		answers[a.PodUID] = a
	}
	compileNamespaces := map[string][]string{}
	for _, rev := range spec.Revisions {
		compileNamespaces[rev.Name] = rev.CompileNamespaces
	}
	optedIn := func(ns, rev string) bool { return slices.Contains(compileNamespaces[rev], ns) }

	// The first pod whose containers were ready is the first whose tree is listed.
	pods = slices.Clone(pods)
	slices.SortFunc(pods, func(a, b volumePod) int {
		return cmp.Or(a.ReadySince.Compare(b.ReadySince), cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})

	var p plan
	deadline := func(at time.Time) {
		if d := at.Sub(now); p.requeueAfter == 0 || d < p.requeueAfter {
			p.requeueAfter = d
		}
	}
	keep := map[types.UID]bool{}
	var ask []volumePod
	var replies []volumePod
	for _, pod := range pods {
		pos, why := place(pod, requests[pod.UID], answers, optedIn, node, timeout, now)
		// A request for a pod without the gate is someone else's, and stays only as long as they keep it.
		if pos != done && pod.Gated && requests[pod.UID] {
			keep[pod.UID] = true
		}
		switch pos {
		case unrequested:
			ask = append(ask, pod)
			deadline(pod.ReadySince.Add(timeout))
		case requested:
			deadline(pod.ReadySince.Add(timeout))
		case answered:
			replies = append(replies, pod)
		case timedOut:
			p.records = append(p.records, recordOf(pod, Timeout, fmt.Sprintf("no answer from the agent within %s of ContainersReady", timeout)))
		case closeNow:
			result := Refused
			if !pod.Gated {
				result = Skipped
			}
			p.records = append(p.records, recordOf(pod, result, why))
		}
	}

	l := listing{status: status, inSpec: map[string]bool{}}
	for _, e := range spec.CompileCaches {
		l.inSpec[e.Name] = true
	}
	l.entries = slices.DeleteFunc(slices.Clone(spec.CompileCaches), func(e v1alpha1.NodeCompileCache) bool {
		return !optedIn(e.Namespace, e.Revision) || treePhase(status, e.Name) == v1alpha1.TreeMissing
	})
	// Stale trees go first, so a pod of their key that answers in the same pass can take their place.
	for _, pod := range replies {
		if a := answers[pod.UID]; a.Phase == v1alpha1.CaptureDone && a.Seed != "" && a.NewFiles > 0 {
			l.entries = slices.DeleteFunc(l.entries, func(e v1alpha1.NodeCompileCache) bool { return e.Name == a.Seed })
		}
	}
	for _, pod := range replies {
		if r, ok := l.reply(pod, answers[pod.UID], now); ok {
			r.AfterApply = true
			p.records = append(p.records, r)
		} else {
			deadline(now.Add(dropDelay))
		}
	}
	p.entries = l.entries

	for _, c := range spec.Captures {
		if keep[c.PodUID] {
			p.captures = append(p.captures, c)
		}
	}
	for _, pod := range ask {
		if len(p.captures) >= v1alpha1.MaxCaptures {
			break
		}
		p.captures = append(p.captures, v1alpha1.NodeCapture{PodUID: pod.UID, CompileKey: v1alpha1.CompileKey{
			Namespace: pod.Namespace, ServiceAccount: pod.ServiceAccount, Revision: pod.Revision, PodKey: pod.Key,
		}})
	}
	for _, r := range p.records {
		if keep[r.UID] && (p.requeueAfter == 0 || p.requeueAfter > dropDelay) {
			p.requeueAfter = dropDelay
		}
	}
	return p
}

// place finds where pod stands, and for closeNow says why.
func place(pod volumePod, asked bool, answers map[types.UID]v1alpha1.NodeCaptureStatus, optedIn func(ns, rev string) bool,
	node string, timeout time.Duration, now time.Time) (position, string) {
	if pod.Recorded {
		return done, ""
	}
	ready := !pod.ReadySince.IsZero()
	if !pod.Gated {
		if !ready {
			return waiting, ""
		}
		if pod.NoCapture != "" {
			return closeNow, pod.NoCapture
		}
		return closeNow, "NoReadinessGate: the pod does not have the readiness gate " + v1alpha1.CompileCacheGate
	}
	_, hasAnswer := answers[pod.UID]
	switch {
	case pod.Restarted != "":
		return closeNow, "ContainerRestarted: container " + pod.Restarted + " has restarted"
	case pod.Ephemeral != "":
		return closeNow, "EphemeralContainer: the pod has the ephemeral container " + pod.Ephemeral
	case pod.NoCapture != "":
		return closeNow, pod.NoCapture
	case pod.Key != pod.VolumeKey:
		return closeNow, fmt.Sprintf("PodKeyMismatch: the volume's compileKey is %q, and the stored pod's key is %s", pod.VolumeKey, pod.Key)
	// Placement can list the namespace on the node after the pod is bound there, and the driver mounts the volume only
	// once it does, so the opt-in counts from ContainersReady. Once asked, an opt-out closes at once, so the tree of an
	// opted-out namespace is never listed.
	case (ready || asked || hasAnswer) && !optedIn(pod.Namespace, pod.Revision):
		return closeNow, fmt.Sprintf("NotOptedIn: namespace %s is not in the compileNamespaces of revision %s on node %s", pod.Namespace, pod.Revision, node)
	}
	if hasAnswer {
		return answered, ""
	}
	switch {
	case !ready:
		return waiting, ""
	case !now.Before(pod.ReadySince.Add(timeout)):
		return timedOut, ""
	case asked:
		return requested, ""
	}
	return unrequested, ""
}

// listing is the entries as one pass changes them.
type listing struct {
	entries []v1alpha1.NodeCompileCache
	// inSpec holds the names the spec listed when the pass began. An entry never changes, and the API server refuses an
	// apply that changes one, so the pass never lists one of these names again.
	inSpec map[string]bool
	status v1alpha1.NodeCacheStatus
}

// reply turns the agent's answer into the pod's result, and lists the tree of a Done answer for a pod that started
// empty unless the node lists a tree of that scope and key already. Over the namespace's cap, or on a full node, the
// namespace's oldest tree makes room. It returns false when the answer waits for the next pass.
func (l *listing) reply(pod volumePod, a v1alpha1.NodeCaptureStatus, now time.Time) (record, bool) {
	switch {
	case a.Phase == v1alpha1.CaptureRefused:
		return recordOf(pod, Refused, "AgentRefused: "+a.Message), true
	case a.Phase == v1alpha1.CaptureFailed:
		return recordOf(pod, Refused, "AgentFailed: "+a.Message), true
	case a.Seed != "" && a.NewFiles > 0:
		return recordOf(pod, Stale, fmt.Sprintf("started from tree %s and wrote %d new files; the tree is removed", a.Seed, a.NewFiles)), true
	case a.Seed != "":
		return recordOf(pod, Hit, "started from tree "+a.Seed), true
	}
	key := v1alpha1.CompileKey{Namespace: pod.Namespace, ServiceAccount: pod.ServiceAccount, Revision: pod.Revision, PodKey: pod.Key}
	if i := slices.IndexFunc(l.entries, func(e v1alpha1.NodeCompileCache) bool { return e.CompileKey == key }); i >= 0 {
		e := l.entries[i]
		if e.Name == a.Name && e.CapturedFrom.Pod == pod.Name {
			// This pass, or one that crashed before it recorded, listed it.
			return recordOf(pod, Captured, "listed tree "+a.Name), true
		}
		return recordOf(pod, Miss, fmt.Sprintf("tree %s of pod %s was listed first", e.Name, e.CapturedFrom.Pod)), true
	}
	if l.inSpec[a.Name] {
		// This pass removed the entry. A missing tree is not worth listing again, and a stale one is listed from this
		// answer by the next pass, which no longer finds the name in the spec.
		if treePhase(l.status, a.Name) == v1alpha1.TreeMissing {
			return recordOf(pod, Refused, "TreeMissing: the agent reports tree "+a.Name+" missing"), true
		}
		return record{}, false
	}
	mine := slices.DeleteFunc(slices.Clone(l.entries), func(e v1alpha1.NodeCompileCache) bool { return e.Namespace != pod.Namespace })
	if len(mine) >= v1alpha1.MaxCompileCachesPerNamespace || len(l.entries) >= v1alpha1.MaxCompileCaches {
		// Room comes from the namespace's own trees, never from one this pass listed, whose pod is recorded with it.
		older := slices.DeleteFunc(slices.Clone(mine), func(e v1alpha1.NodeCompileCache) bool { return !l.inSpec[e.Name] })
		switch {
		case len(older) > 0:
			oldest := slices.MinFunc(older, func(a, b v1alpha1.NodeCompileCache) int {
				return cmp.Or(a.CapturedFrom.At.Compare(b.CapturedFrom.At.Time), cmp.Compare(a.Name, b.Name))
			})
			l.entries = slices.DeleteFunc(l.entries, func(e v1alpha1.NodeCompileCache) bool { return e.Name == oldest.Name })
		case len(mine) > 0:
			return record{}, false
		default:
			return recordOf(pod, Refused, fmt.Sprintf("NodeFull: the node lists %d compile caches, the most it may, and none of namespace %s",
				len(l.entries), pod.Namespace)), true
		}
	}
	l.entries = append(l.entries, v1alpha1.NodeCompileCache{
		Name: a.Name, CompileKey: key, ManifestDigest: a.ManifestDigest, Files: a.Files, Bytes: a.Bytes,
		CapturedFrom: v1alpha1.CaptureOrigin{Pod: pod.Name, At: metav1.NewTime(now).Rfc3339Copy()},
	})
	return recordOf(pod, Captured, "listed tree "+a.Name), true
}

func recordOf(pod volumePod, r Result, message string) record {
	return record{UID: pod.UID, Namespace: pod.Namespace, Name: pod.Name, Result: r, Message: message}
}

func treePhase(status v1alpha1.NodeCacheStatus, name string) v1alpha1.TreePhase {
	if i := slices.IndexFunc(status.CompileCaches, func(s v1alpha1.NodeCompileCacheStatus) bool { return s.Name == name }); i >= 0 {
		return status.CompileCaches[i].Phase
	}
	return ""
}
