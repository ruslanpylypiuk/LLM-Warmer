package compile

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

var t0 = time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

const (
	node = "gpu1"
	rev  = "hf-c30245698e321974"
	key  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	key2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	tree = "cc-00000000000000000000000000000001"
)

func treeName(i int) string { return fmt.Sprintf("cc-%032x", i) }

func uid(name string) types.UID { return types.UID("uid-" + name) }

// pod is a gated pod of team-a whose containers were ready at t0, with equal keys.
func pod(name string, edit ...func(*volumePod)) volumePod {
	p := volumePod{UID: uid(name), Namespace: "team-a", Name: name, ServiceAccount: "default", Gated: true,
		Revision: rev, VolumeKey: key, Key: key, ReadySince: t0}
	for _, e := range edit {
		e(&p)
	}
	return p
}

func notReady(p *volumePod) { p.ReadySince = time.Time{} }
func recorded(p *volumePod) { p.Recorded = true }
func ungated(p *volumePod)  { p.Gated = false }

// nc is gpu1's NodeCache, which opts team-a in for rev.
func nc(edit ...func(*v1alpha1.NodeCache)) *v1alpha1.NodeCache {
	n := &v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: node}, Spec: v1alpha1.NodeCacheSpec{
		Revisions: []v1alpha1.NodeRevision{{Name: rev, AuthorizedNamespaces: []string{"team-a", "team-b"}, CompileNamespaces: []string{"team-a"}}},
	}}
	for _, e := range edit {
		e(n)
	}
	return n
}

func request(name string) v1alpha1.NodeCapture {
	return v1alpha1.NodeCapture{PodUID: uid(name), CompileKey: v1alpha1.CompileKey{Namespace: "team-a", ServiceAccount: "default", Revision: rev, PodKey: key}}
}

func asked(names ...string) func(*v1alpha1.NodeCache) {
	return func(n *v1alpha1.NodeCache) {
		for _, name := range names {
			n.Spec.Captures = append(n.Spec.Captures, request(name))
		}
	}
}

func answer(a v1alpha1.NodeCaptureStatus) func(*v1alpha1.NodeCache) {
	return func(n *v1alpha1.NodeCache) { n.Status.Captures = append(n.Status.Captures, a) }
}

func storedTree(name string) v1alpha1.NodeCaptureStatus {
	return v1alpha1.NodeCaptureStatus{PodUID: uid(name), Phase: v1alpha1.CaptureDone, NewFiles: 2, Name: tree,
		ManifestDigest: "sha256:" + strings.Repeat("a", 64), Files: 2, Bytes: 13}
}

func entry(name, ns, from string, at time.Time) v1alpha1.NodeCompileCache {
	return v1alpha1.NodeCompileCache{Name: name, CompileKey: v1alpha1.CompileKey{Namespace: ns, ServiceAccount: "default", Revision: rev, PodKey: key},
		ManifestDigest: "sha256:" + strings.Repeat("a", 64), Files: 2, Bytes: 13,
		CapturedFrom: v1alpha1.CaptureOrigin{Pod: from, At: metav1.NewTime(at)}}
}

func listed(es ...v1alpha1.NodeCompileCache) func(*v1alpha1.NodeCache) {
	return func(n *v1alpha1.NodeCache) { n.Spec.CompileCaches = append(n.Spec.CompileCaches, es...) }
}

func treeStatus(name string, phase v1alpha1.TreePhase) func(*v1alpha1.NodeCache) {
	return func(n *v1alpha1.NodeCache) {
		n.Status.CompileCaches = append(n.Status.CompileCaches, v1alpha1.NodeCompileCacheStatus{Name: name, Phase: phase})
	}
}

// want is the part of a plan a case checks. Records are compared by pod, result and the reason before the colon.
type want struct {
	requests []string
	entries  []string
	records  []string
	requeue  time.Duration
}

func got(p plan) want {
	var w want
	for _, c := range p.captures {
		w.requests = append(w.requests, strings.TrimPrefix(string(c.PodUID), "uid-"))
	}
	for _, e := range p.entries {
		w.entries = append(w.entries, e.Name)
	}
	for _, r := range p.records {
		reason, _, _ := strings.Cut(r.Message, ":")
		w.records = append(w.records, r.Name+" "+string(r.Result)+" "+reason)
	}
	w.requeue = p.requeueAfter
	return w
}

func TestDecide(t *testing.T) {
	later := t0.Add(10 * time.Second)
	expired := t0.Add(DefaultTimeout)
	cases := []struct {
		name string
		nc   *v1alpha1.NodeCache
		pods []volumePod
		now  time.Time
		want want
	}{
		// Where a gated pod stands.
		{"waiting: containers not ready", nc(), []volumePod{pod("p", notReady)}, later, want{}},
		{"unrequested: ready, asked now, until the deadline", nc(), []volumePod{pod("p")}, later,
			want{requests: []string{"p"}, requeue: 20 * time.Second}},
		{"requested: the request stays until the deadline", nc(asked("p")), []volumePod{pod("p")}, later,
			want{requests: []string{"p"}, requeue: 20 * time.Second}},
		{"requested, containers no longer ready: the request stays", nc(asked("p")), []volumePod{pod("p", notReady)}, expired,
			want{requests: []string{"p"}}},
		{"timed out: recorded, the request stays for this pass", nc(asked("p")), []volumePod{pod("p")}, expired,
			want{requests: []string{"p"}, records: []string{"p timeout no answer from the agent within 30s of ContainersReady"}, requeue: dropDelay}},
		{"timed out before it was asked, as after an outage: recorded, never asked", nc(), []volumePod{pod("p")}, t0.Add(time.Hour),
			want{records: []string{"p timeout no answer from the agent within 30s of ContainersReady"}}},
		{"done: the request goes", nc(asked("p"), answer(storedTree("p")), listed(entry(tree, "team-a", "p", t0))), []volumePod{pod("p", recorded)}, later,
			want{entries: []string{tree}}},
		{"a request whose pod is gone goes", nc(asked("gone")), nil, later, want{}},

		// Closed at once, with the request kept for the pass if there is one.
		{"a container restarted", nc(asked("p")), []volumePod{pod("p", func(p *volumePod) { p.Restarted = "vllm" })}, later,
			want{requests: []string{"p"}, records: []string{"p refused ContainerRestarted"}, requeue: dropDelay}},
		{"a container restarted before it was ready", nc(), []volumePod{pod("p", notReady, func(p *volumePod) { p.Restarted = "vllm" })}, later,
			want{records: []string{"p refused ContainerRestarted"}}},
		{"an ephemeral container", nc(), []volumePod{pod("p", func(p *volumePod) { p.Ephemeral = "debugger" })}, later,
			want{records: []string{"p refused EphemeralContainer"}}},
		{"the stored pod cannot be captured", nc(), []volumePod{pod("p", func(p *volumePod) { p.NoCapture = "ImageNotPinned: tag" })}, later,
			want{records: []string{"p refused ImageNotPinned"}}},
		{"the keys differ, as with a hand-written key", nc(), []volumePod{pod("p", func(p *volumePod) { p.VolumeKey = key2 })}, later,
			want{records: []string{"p refused PodKeyMismatch"}}},
		{"the namespace opted out", nc(asked("p")), []volumePod{pod("p", func(p *volumePod) { p.Namespace = "team-b" })}, later,
			want{requests: []string{"p"}, records: []string{"p refused NotOptedIn"}, requeue: dropDelay}},
		{"the namespace opted out while asked, containers no longer ready", nc(asked("p")), []volumePod{pod("p", notReady, func(p *volumePod) { p.Namespace = "team-b" })}, later,
			want{requests: []string{"p"}, records: []string{"p refused NotOptedIn"}, requeue: dropDelay}},
		{"the node has no NodeCache", nil, []volumePod{pod("p")}, later, want{records: []string{"p refused NotOptedIn"}}},
		// Placement can list the namespace on the node after the pod is bound there. The driver mounts the volume only then.
		{"not opted in yet, containers not ready: waiting", nc(), []volumePod{pod("p", notReady, func(p *volumePod) { p.Namespace = "team-b" })}, later, want{}},
		{"no NodeCache yet, containers not ready: waiting", nil, []volumePod{pod("p", notReady)}, later, want{}},
		{"a close rule wins over an answer", nc(asked("p"), answer(storedTree("p"))), []volumePod{pod("p", func(p *volumePod) { p.Restarted = "vllm" })}, later,
			want{requests: []string{"p"}, records: []string{"p refused ContainerRestarted"}, requeue: dropDelay}},

		// A pod without the gate.
		{"ungated, not ready: nothing yet", nc(), []volumePod{pod("p", ungated, notReady)}, later, want{}},
		{"ungated, ready, cannot be captured: skipped with why", nc(), []volumePod{pod("p", ungated, func(p *volumePod) { p.NoCapture = "ImageNotPinned: tag" })}, later,
			want{records: []string{"p skipped ImageNotPinned"}}},
		{"ungated, ready, capturable: skipped, no gate", nc(), []volumePod{pod("p", ungated)}, later,
			want{records: []string{"p skipped NoReadinessGate"}}},
		{"ungated, recorded", nc(), []volumePod{pod("p", ungated, recorded)}, later, want{}},
		{"ungated, with a request someone else wrote: not kept", nc(asked("p")), []volumePod{pod("p", ungated)}, later,
			want{records: []string{"p skipped NoReadinessGate"}}},

		// Answers.
		{"captured: the tree is listed", nc(asked("p"), answer(storedTree("p"))), []volumePod{pod("p")}, later,
			want{requests: []string{"p"}, entries: []string{tree}, records: []string{"p captured listed tree " + tree}, requeue: dropDelay}},
		{"captured after a crash that listed it", nc(asked("p"), answer(storedTree("p")), listed(entry(tree, "team-a", "p", t0))), []volumePod{pod("p")}, later,
			want{requests: []string{"p"}, entries: []string{tree}, records: []string{"p captured listed tree " + tree}, requeue: dropDelay}},
		{"miss: another pod's tree of the key is listed", nc(asked("p"), answer(storedTree("p")), listed(entry(treeName(9), "team-a", "q", t0))), []volumePod{pod("p")}, later,
			want{requests: []string{"p"}, entries: []string{treeName(9)}, records: []string{"p miss tree " + treeName(9) + " of pod q was listed first"}, requeue: dropDelay}},
		{"miss: the same files from another pod", nc(asked("p"), answer(storedTree("p")), listed(entry(tree, "team-a", "q", t0))), []volumePod{pod("p")}, later,
			want{requests: []string{"p"}, entries: []string{tree}, records: []string{"p miss tree " + tree + " of pod q was listed first"}, requeue: dropDelay}},
		{"hit", nc(asked("p"), listed(entry(tree, "team-a", "q", t0)), answer(v1alpha1.NodeCaptureStatus{PodUID: uid("p"), Phase: v1alpha1.CaptureDone, Seed: tree})),
			[]volumePod{pod("p")}, later,
			want{requests: []string{"p"}, entries: []string{tree}, records: []string{"p hit started from tree " + tree}, requeue: dropDelay}},
		{"stale: the seed's entry goes", nc(asked("p"), listed(entry(tree, "team-a", "q", t0)), answer(v1alpha1.NodeCaptureStatus{PodUID: uid("p"), Phase: v1alpha1.CaptureDone, Seed: tree, NewFiles: 3})),
			[]volumePod{pod("p")}, later,
			want{requests: []string{"p"}, records: []string{"p stale started from tree " + tree + " and wrote 3 new files; the tree is removed"}, requeue: dropDelay}},
		{"stale and a capture of the key in one pass: the new tree takes the place",
			nc(asked("p", "q"), listed(entry(treeName(9), "team-a", "old", t0)),
				answer(v1alpha1.NodeCaptureStatus{PodUID: uid("p"), Phase: v1alpha1.CaptureDone, Seed: treeName(9), NewFiles: 1}),
				answer(storedTree("q"))),
			[]volumePod{pod("q", func(p *volumePod) { p.ReadySince = t0.Add(-time.Second) }), pod("p")}, later,
			want{requests: []string{"p", "q"}, entries: []string{tree}, records: []string{"q captured listed tree " + tree, "p stale started from tree " + treeName(9) + " and wrote 1 new files; the tree is removed"}, requeue: dropDelay}},
		{"the agent refused", nc(asked("p"), answer(v1alpha1.NodeCaptureStatus{PodUID: uid("p"), Phase: v1alpha1.CaptureRefused, Message: "a symlink"})), []volumePod{pod("p")}, later,
			want{requests: []string{"p"}, records: []string{"p refused AgentRefused"}, requeue: dropDelay}},
		{"the agent failed", nc(asked("p"), answer(v1alpha1.NodeCaptureStatus{PodUID: uid("p"), Phase: v1alpha1.CaptureFailed, Message: "no GPU"})), []volumePod{pod("p")}, later,
			want{requests: []string{"p"}, records: []string{"p refused AgentFailed"}, requeue: dropDelay}},
		{"an answer after the deadline still counts", nc(asked("p"), answer(storedTree("p"))), []volumePod{pod("p")}, expired.Add(time.Minute),
			want{requests: []string{"p"}, entries: []string{tree}, records: []string{"p captured listed tree " + tree}, requeue: dropDelay}},
		{"an answer while the containers are not ready counts", nc(asked("p"), answer(storedTree("p"))), []volumePod{pod("p", notReady)}, later,
			want{requests: []string{"p"}, entries: []string{tree}, records: []string{"p captured listed tree " + tree}, requeue: dropDelay}},
		{"two pods of one key answer in one pass: the first ready is listed",
			nc(asked("a", "b"), answer(storedTree("b")), answer(func() v1alpha1.NodeCaptureStatus {
				a := storedTree("a")
				a.Name = treeName(7)
				return a
			}())),
			[]volumePod{pod("b"), pod("a", func(p *volumePod) { p.ReadySince = t0.Add(-time.Second) })}, later,
			want{requests: []string{"a", "b"}, entries: []string{treeName(7)}, records: []string{"a captured listed tree " + treeName(7), "b miss tree " + treeName(7) + " of pod a was listed first"}, requeue: dropDelay}},

		// The four removal rules.
		{"opt-out: an entry of a namespace that left compileNamespaces goes", nc(listed(entry(tree, "team-b", "p", t0))), nil, later, want{}},
		{"revision gone: an entry of a revision the node no longer holds goes", nc(listed(func() v1alpha1.NodeCompileCache {
			e := entry(tree, "team-a", "p", t0)
			e.Revision = "hf-0000000000000000"
			return e
		}())), nil, later, want{}},
		{"Missing: an entry whose tree is missing goes", nc(listed(entry(tree, "team-a", "p", t0)), treeStatus(tree, v1alpha1.TreeMissing)), nil, later, want{}},
		{"Ready, and not yet reported: kept", nc(listed(entry(tree, "team-a", "p", t0), func() v1alpha1.NodeCompileCache {
			e := entry(treeName(2), "team-a", "q", t0)
			e.PodKey = key2
			return e
		}()), treeStatus(tree, v1alpha1.TreeReady)), nil, later,
			want{entries: []string{tree, treeName(2)}}},

		// An entry never changes, so a name the spec holds is never listed again in the pass that removes it.
		{"a stale seed and a capture of the same files: the capture waits for the next pass",
			nc(asked("p", "q"), listed(entry(tree, "team-a", "old", t0)),
				answer(v1alpha1.NodeCaptureStatus{PodUID: uid("p"), Phase: v1alpha1.CaptureDone, Seed: tree, NewFiles: 1}),
				answer(storedTree("q"))),
			[]volumePod{pod("q", func(p *volumePod) { p.ReadySince = t0.Add(-time.Second) }), pod("p")}, later,
			want{requests: []string{"p", "q"}, records: []string{"p stale started from tree " + tree + " and wrote 1 new files; the tree is removed"}, requeue: dropDelay}},
		{"listed, then Missing before the result: refused, not listed again",
			nc(asked("p"), answer(storedTree("p")), listed(entry(tree, "team-a", "p", t0)), treeStatus(tree, v1alpha1.TreeMissing)),
			[]volumePod{pod("p")}, later,
			want{requests: []string{"p"}, records: []string{"p refused TreeMissing"}, requeue: dropDelay}},
		{"Missing, and another pod captures the same files: refused",
			nc(asked("q"), answer(storedTree("q")), listed(entry(tree, "team-a", "p", t0)), treeStatus(tree, v1alpha1.TreeMissing)),
			[]volumePod{pod("q")}, later,
			want{requests: []string{"q"}, records: []string{"q refused TreeMissing"}, requeue: dropDelay}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := decide(node, c.nc, c.pods, DefaultTimeout, c.now)
			if g := got(p); !reflect.DeepEqual(g, c.want) {
				t.Errorf("plan\n got  %+v\n want %+v", g, c.want)
			}
			if c.nc != nil {
				if err := refusal(c.nc, p); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

func TestOverTheCapTheOldestEntryOfTheNamespaceGoes(t *testing.T) {
	var es []v1alpha1.NodeCompileCache
	for i := range v1alpha1.MaxCompileCachesPerNamespace {
		e := entry(treeName(100+i), "team-a", fmt.Sprintf("old-%d", i), t0.Add(-time.Duration(i)*time.Hour))
		e.PodKey = fmt.Sprintf("sha256:%064x", i)
		es = append(es, e)
	}
	// Another namespace's older tree stays.
	other := entry(treeName(200), "team-b", "x", t0.Add(-100*time.Hour))
	n := nc(listed(es...), listed(other), asked("p"), answer(storedTree("p")), func(n *v1alpha1.NodeCache) {
		n.Spec.Revisions[0].CompileNamespaces = []string{"team-a", "team-b"}
	})
	p := decide(node, n, []volumePod{pod("p")}, DefaultTimeout, t0)
	if err := refusal(n, p); err != nil {
		t.Error(err)
	}
	var names []string
	for _, e := range p.entries {
		names = append(names, e.Name)
	}
	oldest := treeName(100 + v1alpha1.MaxCompileCachesPerNamespace - 1)
	if slices.Contains(names, oldest) || !slices.Contains(names, tree) || !slices.Contains(names, other.Name) {
		t.Errorf("entries = %v, want %s replaced by %s and %s kept", names, oldest, tree, other.Name)
	}
	if len(p.entries) != v1alpha1.MaxCompileCachesPerNamespace+1 {
		t.Errorf("%d entries, want %d", len(p.entries), v1alpha1.MaxCompileCachesPerNamespace+1)
	}
}

// The cap never removes a tree listed in the same pass, whose pod is recorded captured with it: the ninth capture of a
// namespace in one pass waits for the next, which removes the oldest.
func TestTheCapRemovesNoTreeOfItsOwnPass(t *testing.T) {
	c := &cluster{t: t, nc: nc(), pods: map[string]*volumePod{}, recorded: map[string][]Result{}, asked: map[string]int{}}
	for i := range v1alpha1.MaxCompileCachesPerNamespace + 1 {
		name := fmt.Sprintf("p%d", i)
		p := pod(name, func(p *volumePod) {
			p.Key = fmt.Sprintf("sha256:%064x", i)
			p.VolumeKey = p.Key
			p.ReadySince = t0.Add(time.Duration(i) * time.Millisecond)
		})
		c.pods[name] = &p
	}
	now := t0.Add(5 * time.Second)
	c.step(now, 99)
	c.answer()
	p := c.step(now, 99)
	listed := map[string]bool{}
	for _, e := range p.entries {
		listed[e.CapturedFrom.Pod] = true
	}
	for _, r := range p.records {
		if r.Result == Captured && !listed[r.Name] {
			t.Errorf("%s is recorded captured, and its tree is not listed", r.Name)
		}
	}
	if len(p.records) != v1alpha1.MaxCompileCachesPerNamespace || p.requeueAfter != dropDelay {
		t.Errorf("%d records, requeue %v; want %d and %v", len(p.records), p.requeueAfter, v1alpha1.MaxCompileCachesPerNamespace, dropDelay)
	}
	c.step(now, 99)
	c.step(now, 99)
	for name := range c.pods {
		if r := c.recorded[name]; !reflect.DeepEqual(r, []Result{Captured}) {
			t.Errorf("%s recorded %v, want captured once", name, r)
		}
	}
	if es := c.nc.Spec.CompileCaches; len(es) != v1alpha1.MaxCompileCachesPerNamespace || slices.ContainsFunc(es, func(e v1alpha1.NodeCompileCache) bool { return e.CapturedFrom.Pod == "p0" }) {
		t.Errorf("entries = %+v, want %d without p0's, the oldest", es, v1alpha1.MaxCompileCachesPerNamespace)
	}
}

// fullNode lists MaxCompileCaches entries: held of team-a, each an hour older than the one before, and the rest of
// other namespaces, older than all of them.
func fullNode(held int) *v1alpha1.NodeCache {
	var es []v1alpha1.NodeCompileCache
	namespaces := []string{"team-a"}
	for i := range held {
		e := entry(treeName(200+i), "team-a", fmt.Sprintf("a-%d", i), t0.Add(-time.Duration(i+1)*time.Hour))
		e.PodKey = fmt.Sprintf("sha256:%064x", 1000+i)
		es = append(es, e)
	}
	for i := range v1alpha1.MaxCompileCaches - held {
		ns := fmt.Sprintf("ns-%d", i/v1alpha1.MaxCompileCachesPerNamespace)
		e := entry(treeName(100+i), ns, "x", t0.Add(-100*time.Hour))
		e.PodKey = fmt.Sprintf("sha256:%064x", i)
		es = append(es, e)
		if !slices.Contains(namespaces, ns) {
			namespaces = append(namespaces, ns)
		}
	}
	return nc(listed(es...), func(n *v1alpha1.NodeCache) {
		n.Spec.Revisions[0].CompileNamespaces = namespaces
		n.Spec.Revisions[0].AuthorizedNamespaces = namespaces
	})
}

// A full node makes room only from the namespace's own trees, and refuses a namespace that holds none.
func TestAFullNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		held   int
		record string
		gone   string
	}{
		{"the namespace holds no tree: refused", 0, "p refused NodeFull", ""},
		{"the namespace holds trees: its oldest goes", 3, "p captured listed tree " + tree, treeName(202)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := fullNode(tc.held)
			asked("p")(n)
			answer(storedTree("p"))(n)
			p := decide(node, n, []volumePod{pod("p")}, DefaultTimeout, t0)
			if err := refusal(n, p); err != nil {
				t.Error(err)
			}
			if w := got(p); len(p.entries) != v1alpha1.MaxCompileCaches || len(w.records) != 1 || w.records[0] != tc.record {
				t.Errorf("%d entries, records %v; want %d and %s", len(p.entries), w.records, v1alpha1.MaxCompileCaches, tc.record)
			}
			for _, e := range n.Spec.CompileCaches {
				kept := slices.ContainsFunc(p.entries, func(have v1alpha1.NodeCompileCache) bool { return have.Name == e.Name })
				if kept == (e.Name == tc.gone) {
					t.Errorf("entry %s of %s kept: %v", e.Name, e.Namespace, kept)
				}
			}
		})
	}
}

// A full node never removes a tree the same pass listed: a second capture of the namespace waits for the next pass.
func TestAFullNodeRemovesNoTreeOfItsOwnPass(t *testing.T) {
	n := fullNode(0)
	n.Spec.CompileCaches = n.Spec.CompileCaches[1:]
	second := storedTree("q")
	second.Name = treeName(2)
	asked("p", "q")(n)
	answer(storedTree("p"))(n)
	answer(second)(n)
	p := decide(node, n, []volumePod{pod("p"), pod("q", func(p *volumePod) {
		p.Key, p.VolumeKey, p.ReadySince = key2, key2, t0.Add(time.Second)
	})}, DefaultTimeout, t0.Add(5*time.Second))
	if err := refusal(n, p); err != nil {
		t.Error(err)
	}
	if w := got(p); len(p.entries) != v1alpha1.MaxCompileCaches || !reflect.DeepEqual(w.records, []string{"p captured listed tree " + tree}) || p.requeueAfter != dropDelay {
		t.Errorf("%d entries, records %v, requeue %v; want %d, p captured and %v", len(p.entries), w.records, p.requeueAfter, v1alpha1.MaxCompileCaches, dropDelay)
	}
}

func TestRequestsStopAtTheBound(t *testing.T) {
	var pods []volumePod
	for i := range v1alpha1.MaxCaptures + 2 {
		pods = append(pods, pod(fmt.Sprintf("p%02d", i), func(p *volumePod) { p.ReadySince = t0.Add(time.Duration(i) * time.Millisecond) }))
	}
	p := decide(node, nc(), pods, DefaultTimeout, t0.Add(time.Second))
	if len(p.captures) != v1alpha1.MaxCaptures || p.captures[0].PodUID != uid("p00") {
		t.Fatalf("%d requests starting with %s, want %d starting with p00", len(p.captures), p.captures[0].PodUID, v1alpha1.MaxCaptures)
	}
	// The pods left out time out like the others.
	p = decide(node, nc(func(n *v1alpha1.NodeCache) { n.Spec.Captures = p.captures }), pods, DefaultTimeout, t0.Add(time.Minute))
	if len(p.records) != len(pods) {
		t.Errorf("%d timeouts, want %d", len(p.records), len(pods))
	}
}

func TestRequestCarriesTheControllersKey(t *testing.T) {
	p := decide(node, nc(), []volumePod{pod("p", func(p *volumePod) { p.ServiceAccount = "engine" })}, DefaultTimeout, t0)
	want := v1alpha1.NodeCapture{PodUID: uid("p"), CompileKey: v1alpha1.CompileKey{Namespace: "team-a", ServiceAccount: "engine", Revision: rev, PodKey: key}}
	if len(p.captures) != 1 || p.captures[0] != want {
		t.Errorf("requests = %v, want %v", p.captures, want)
	}
}

func TestAListedEntryRecordsWhenAndFromWhom(t *testing.T) {
	now := t0.Add(1500 * time.Millisecond)
	p := decide(node, nc(asked("p"), answer(storedTree("p"))), []volumePod{pod("p")}, DefaultTimeout, now)
	want := entry(tree, "team-a", "p", t0.Add(time.Second))
	if !reflect.DeepEqual(p.entries, []v1alpha1.NodeCompileCache{want}) {
		t.Errorf("entries = %+v, want %+v", p.entries, want)
	}
}

// cluster is what the API server holds: one NodeCache and the pods' records. step runs one pass, and stops after the
// apply or after n of its records, as a crash would.
type cluster struct {
	t        *testing.T
	nc       *v1alpha1.NodeCache
	pods     map[string]*volumePod
	recorded map[string][]Result
	asked    map[string]int
}

func (c *cluster) step(now time.Time, records int) plan {
	var pods []volumePod
	for _, p := range c.pods {
		pods = append(pods, *p)
	}
	p := decide(node, c.nc, pods, DefaultTimeout, now)
	if err := refusal(c.nc, p); err != nil {
		c.t.Fatal(err)
	}
	for _, r := range p.captures {
		if !slices.ContainsFunc(c.nc.Spec.Captures, func(have v1alpha1.NodeCapture) bool { return have.PodUID == r.PodUID }) {
			c.asked[string(r.PodUID)]++
		}
	}
	c.nc.Spec.Captures, c.nc.Spec.CompileCaches = p.captures, p.entries
	// The agent keeps an answer while its request is in the spec.
	c.nc.Status.Captures = slices.DeleteFunc(c.nc.Status.Captures, func(a v1alpha1.NodeCaptureStatus) bool {
		return !slices.ContainsFunc(p.captures, func(r v1alpha1.NodeCapture) bool { return r.PodUID == a.PodUID })
	})
	for i, r := range p.records {
		if i == records {
			break
		}
		c.pods[r.Name].Recorded = true
		c.recorded[r.Name] = append(c.recorded[r.Name], r.Result)
	}
	return p
}

// answer has the agent answer every request without an answer, as storedTree, with the tree named after the pod.
func (c *cluster) answer() {
	for _, r := range c.nc.Spec.Captures {
		if slices.ContainsFunc(c.nc.Status.Captures, func(a v1alpha1.NodeCaptureStatus) bool { return a.PodUID == r.PodUID }) {
			continue
		}
		name := strings.TrimPrefix(string(r.PodUID), "uid-")
		a := storedTree(name)
		a.Name = treeName(int(name[len(name)-1]))
		c.nc.Status.Captures = append(c.nc.Status.Captures, a)
	}
}

// A crash after any step, at any record, leaves a state the next passes finish from: one request per pod, each result
// recorded once, the first pod's tree listed, and no request left.
func TestCrashBetweenStepsConverges(t *testing.T) {
	for crash := range 4 {
		t.Run(fmt.Sprintf("records written before the crash: %d", crash), func(t *testing.T) {
			c := &cluster{t: t, nc: nc(), pods: map[string]*volumePod{}, recorded: map[string][]Result{}, asked: map[string]int{}}
			for i, name := range []string{"p1", "p2", "p3"} {
				p := pod(name, func(p *volumePod) { p.ReadySince = t0.Add(time.Duration(i) * time.Second) })
				c.pods[name] = &p
			}
			now := t0.Add(5 * time.Second)
			c.step(now, 0)
			c.answer()
			c.step(now, crash)
			for range 3 {
				c.step(now, 99)
			}
			for name, n := range c.asked {
				if n != 1 {
					t.Errorf("%s asked %d times, want once", name, n)
				}
			}
			want := map[string][]Result{"p1": {Captured}, "p2": {Miss}, "p3": {Miss}}
			if !reflect.DeepEqual(c.recorded, want) {
				t.Errorf("records = %v, want %v", c.recorded, want)
			}
			if len(c.nc.Spec.Captures) != 0 || len(c.nc.Spec.CompileCaches) != 1 || c.nc.Spec.CompileCaches[0].CapturedFrom.Pod != "p1" {
				t.Errorf("spec = %+v, want no request and p1's tree", c.nc.Spec)
			}
		})
	}
}

// A pod that started empty and stored the files of a tree that another pod found stale is listed one pass later, as a
// new entry of the same name.
func TestAStaleNameIsListedAgainFromTheNextPass(t *testing.T) {
	c := &cluster{t: t, nc: nc(asked("p", "q"), listed(entry(tree, "team-a", "old", t0)),
		answer(v1alpha1.NodeCaptureStatus{PodUID: uid("p"), Phase: v1alpha1.CaptureDone, Seed: tree, NewFiles: 1}),
		answer(storedTree("q"))), pods: map[string]*volumePod{}, recorded: map[string][]Result{}, asked: map[string]int{}}
	for _, name := range []string{"p", "q"} {
		p := pod(name)
		c.pods[name] = &p
	}
	now := t0.Add(5 * time.Second)
	for range 3 {
		c.step(now, 99)
	}
	if want := map[string][]Result{"p": {Stale}, "q": {Captured}}; !reflect.DeepEqual(c.recorded, want) {
		t.Errorf("records = %v, want %v", c.recorded, want)
	}
	if es := c.nc.Spec.CompileCaches; len(es) != 1 || es[0].Name != tree || es[0].CapturedFrom.Pod != "q" || len(c.nc.Spec.Captures) != 0 {
		t.Errorf("spec = %+v, want q's tree and no request", c.nc.Spec)
	}
}

// A crash after a tree is listed and before its pod's result leaves the pod to a later pass. If the tree is missing by
// then, the pod is refused and the entry goes.
func TestATreeMissingAfterACrashIsRefused(t *testing.T) {
	c := &cluster{t: t, nc: nc(), pods: map[string]*volumePod{}, recorded: map[string][]Result{}, asked: map[string]int{}}
	p := pod("c")
	c.pods["c"] = &p
	now := t0.Add(5 * time.Second)
	c.step(now, 0)
	c.answer()
	c.step(now, 0)
	if len(c.nc.Spec.CompileCaches) != 1 {
		t.Fatalf("entries = %+v, want c's tree", c.nc.Spec.CompileCaches)
	}
	treeStatus(c.nc.Spec.CompileCaches[0].Name, v1alpha1.TreeMissing)(c.nc)
	for range 2 {
		c.step(now, 99)
	}
	if r := c.recorded["c"]; len(r) != 1 || r[0] != Refused {
		t.Errorf("c recorded %v, want refused", r)
	}
	if len(c.nc.Spec.CompileCaches) != 0 || len(c.nc.Spec.Captures) != 0 {
		t.Errorf("spec = %+v, want empty", c.nc.Spec)
	}
}

// A pass over its own result changes nothing.
func TestDecideIsAFixedPoint(t *testing.T) {
	c := &cluster{t: t, nc: nc(), pods: map[string]*volumePod{}, recorded: map[string][]Result{}, asked: map[string]int{}}
	p := pod("p")
	c.pods["p"] = &p
	c.step(t0, 99)
	c.answer()
	c.step(t0, 99)
	c.step(t0, 99)
	before := c.nc.DeepCopy()
	if p := c.step(t0, 99); len(p.records) != 0 || p.requeueAfter != 0 {
		t.Errorf("a settled node gave %+v", p)
	}
	if !reflect.DeepEqual(before, c.nc) {
		t.Errorf("a settled node changed from %+v to %+v", before, c.nc)
	}
}

func TestResultReason(t *testing.T) {
	for _, r := range Results {
		if got := Result(strings.ToLower(r.Reason())); got != r || r.Reason()[0] < 'A' || r.Reason()[0] > 'Z' {
			t.Errorf("%s.Reason() = %s", r, r.Reason())
		}
	}
}
