package placement

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

var t0 = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

const gb = int64(1) << 30

var gpu = map[string]string{"gpu": "true"}

type world struct {
	// src is where nodes fetch from, the mirror when empty.
	src v1alpha1.FetchSource
	// reserve is the disk reserve percent, none when zero.
	reserve int
	// imageWarm turns image warming on.
	imageWarm bool
	nodes     []corev1.Node
	caches    []v1alpha1.ModelCache
	revs      []v1alpha1.ModelRevision
	ncs       []v1alpha1.NodeCache
}

func (w world) plan() Changes { return w.planAt(t0) }

// planAt runs Plan at now, and panics if Plan wrote to its input: the reconciler gives it the informer cache's own
// objects.
func (w world) planAt(now time.Time) Changes {
	in := w.deepCopy()
	ch := Plan(cmp.Or(w.src, v1alpha1.SourceMirror), w.reserve, w.imageWarm, w.nodes, w.caches, w.revs, w.ncs, now)
	for name, same := range map[string]bool{
		"nodes":       reflect.DeepEqual(in.nodes, w.nodes),
		"caches":      reflect.DeepEqual(in.caches, w.caches),
		"revisions":   reflect.DeepEqual(in.revs, w.revs),
		"node caches": reflect.DeepEqual(in.ncs, w.ncs),
	} {
		if !same {
			panic("Plan changed its input " + name)
		}
	}
	return ch
}

func (w world) deepCopy() world {
	w.nodes, w.caches, w.revs, w.ncs = deepCopies(w.nodes), deepCopies(w.caches), deepCopies(w.revs), deepCopies(w.ncs)
	return w
}

func deepCopies[T any, P interface {
	*T
	DeepCopyInto(*T)
}](s []T) []T {
	if s == nil {
		return nil
	}
	out := make([]T, len(s))
	for i := range s {
		P(&s[i]).DeepCopyInto(&out[i])
	}
	return out
}

// node is a node whose kubelet is Ready.
func node(name string, labels map[string]string, taints ...string) corev1.Node {
	n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Labels: maps.Clone(labels)}}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	for _, k := range taints {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: k, Effect: corev1.TaintEffectNoSchedule})
	}
	return n
}

// unready sets n's kubelet Ready condition to status, or removes it when status is empty.
func unready(n corev1.Node, status corev1.ConditionStatus) corev1.Node {
	n.Status.Conditions = nil
	if status != "" {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	}
	return n
}

func cordoned(n corev1.Node) corev1.Node {
	n.Spec.Unschedulable = true
	return n
}

// labelled adds ready labels for revs to a copy of labels.
func labelled(labels map[string]string, revs ...string) map[string]string {
	out := maps.Clone(labels)
	if out == nil {
		out = map[string]string{}
	}
	for _, r := range revs {
		out[LabelPrefix+r] = LabelValue
	}
	return out
}

func cache(ns, name, rev string, maxNodes int32, sel map[string]string) v1alpha1.ModelCache {
	return v1alpha1.ModelCache{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Generation: 1},
		Spec: v1alpha1.ModelCacheSpec{
			Placement: v1alpha1.Placement{NodeSelector: sel},
			Rollout:   v1alpha1.Rollout{MaxConcurrentNodes: maxNodes},
		},
		Status: v1alpha1.ModelCacheStatus{ResolvedRevision: rev},
	}
}

func revision(name string, size int64, namespaces ...string) v1alpha1.ModelRevision {
	return v1alpha1.ModelRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.ModelRevisionSpec{Files: []v1alpha1.RevisionFile{{Path: "model.safetensors", Size: size}}},
		Status: v1alpha1.ModelRevisionStatus{
			AuthorizedNamespaces: namespaces,
			Mirror:               &v1alpha1.Mirror{URI: "s3://mirror/modelwarm"},
		},
	}
}

// held is one revision in a NodeCache: in its spec, and in its status unless phase is empty.
type held struct {
	name     string
	phase    v1alpha1.RevisionPhase
	bytes    int64
	verified time.Time
}

func failed(name string) held { return held{name: name, phase: v1alpha1.PhaseFailed} }

// written says placement created nc at, and added each of its revisions then.
func written(nc v1alpha1.NodeCache, at time.Time) v1alpha1.NodeCache {
	nc.CreationTimestamp = metav1.NewTime(at)
	for _, r := range nc.Spec.Revisions {
		nc = placedAt(nc, r.Name, at)
	}
	return nc
}

// placedAt says placement added rev to nc at.
func placedAt(nc v1alpha1.NodeCache, rev string, at time.Time) v1alpha1.NodeCache {
	a := maps.Clone(nc.Annotations)
	if a == nil {
		a = map[string]string{}
	}
	a[v1alpha1.PlacedAnnotationPrefix+rev] = at.UTC().Format(time.RFC3339)
	nc.Annotations = a
	return nc
}

func ready(name string) held { return held{name: name, phase: v1alpha1.PhaseReady, verified: t0} }

func fetching(name string) held { return held{name: name, phase: v1alpha1.PhaseFetching} }

func pending(name string) held { return held{name: name, phase: v1alpha1.PhasePending} }

// nodeCache is a node's NodeCache, with its revisions placed at t0. free < 0 means the agent has not reported its disk
// yet.
func nodeCache(name string, free int64, revs ...held) v1alpha1.NodeCache {
	nc := v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if free >= 0 {
		nc.Status.CapacityBytes, nc.Status.FreeBytes = 1000*gb, free
	}
	for _, h := range revs {
		// As placement writes it for the mirror.
		nc.Spec.Revisions = append(nc.Spec.Revisions, v1alpha1.NodeRevision{Name: h.name, Warm: v1alpha1.WarmOnMount, Source: v1alpha1.SourceMirror})
		nc = placedAt(nc, h.name, t0)
		if h.phase == "" {
			continue
		}
		s := v1alpha1.NodeRevisionStatus{Name: h.name, Phase: h.phase, Bytes: h.bytes}
		if h.phase == v1alpha1.PhaseReady {
			at := metav1.NewTime(h.verified)
			s.VerifiedAt = &at
		}
		nc.Status.Revisions = append(nc.Status.Revisions, s)
	}
	return nc
}

// reserved has nc's agent report n bytes preallocated for chunks not fetched yet.
func reserved(nc v1alpha1.NodeCache, n int64) v1alpha1.NodeCache {
	nc.Status.ReservedBytes = n
	return nc
}

// summary is Changes in a shape a table can spell out.
type summary struct {
	Specs    map[string]string // node: its revisions, comma-separated
	Labels   map[string]string // node: its ready-label revisions, comma-separated
	Untaint  []string
	Statuses map[string]string // ns/name: "desired/ready/fetching/failed[ noRoom=<n>][ silent=<n>] Ready=<status>/<reason>"
}

func summarize(ch Changes) summary {
	s := summary{Specs: map[string]string{}, Labels: map[string]string{}, Untaint: ch.Untaint, Statuses: map[string]string{}}
	for _, nc := range ch.NodeCaches {
		var names []string
		for _, r := range nc.Revisions {
			names = append(names, r.Name)
		}
		s.Specs[nc.Node] = strings.Join(names, ",")
	}
	for _, l := range ch.Labels {
		var revs []string
		for _, k := range slices.Sorted(maps.Keys(l.Labels)) {
			revs = append(revs, strings.TrimPrefix(k, LabelPrefix))
		}
		s.Labels[l.Node] = strings.Join(revs, ",")
	}
	for _, st := range ch.Statuses {
		n := st.Nodes
		extra := ""
		if n.NoRoom > 0 {
			extra += fmt.Sprintf(" noRoom=%d", n.NoRoom)
		}
		if n.Silent > 0 {
			extra += fmt.Sprintf(" silent=%d", n.Silent)
		}
		s.Statuses[st.Namespace+"/"+st.Name] = fmt.Sprintf("%d/%d/%d/%d%s Ready=%s/%s", n.Desired, n.Ready, n.Fetching, n.Failed, extra, st.Ready.Status, st.Ready.Reason)
	}
	return s
}

func TestPlan(t *testing.T) {
	for _, tc := range []struct {
		name string
		w    world
		want summary
	}{
		{
			name: "selector picks the matching nodes and creates their NodeCaches",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", nil), node("c", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb, "team-a")},
			},
			want: summary{
				Specs:    map[string]string{"a": "r1", "c": "r1"},
				Statuses: map[string]string{"team-a/qwen": "2/0/0/0 Ready=False/Warming"},
			},
		},
		{
			name: "an empty selector picks every node",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", nil)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, nil)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
			},
			want: summary{
				Specs:    map[string]string{"a": "r1", "b": "r1"},
				Statuses: map[string]string{"team-a/qwen": "2/0/0/0 Ready=False/Warming"},
			},
		},
		{
			name: "with no disk reserve, a node without room is skipped and counted, and unknown free space counts as room",
			w: world{
				nodes:  []corev1.Node{node("full", gpu), node("roomy", gpu), node("unreported", gpu), node("new", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 10*gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("full", 9*gb), nodeCache("roomy", 10*gb), nodeCache("unreported", -1)},
			},
			want: summary{
				Specs:    map[string]string{"new": "r1", "roomy": "r1", "unreported": "r1"},
				Statuses: map[string]string{"team-a/qwen": "3/0/0/0 noRoom=1 Ready=False/Warming"},
			},
		},
		{
			name: "bytes a revision in the spec still has to fetch are not room",
			w: world{
				nodes:  []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "big", "r1", 4, gpu), cache("team-a", "next", "r2", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 10*gb), revision("r2", 7*gb)},
				// 12 GB free, but r1 needs 6 more, so r2 (7 GB) does not fit in the 6 left after it.
				ncs: []v1alpha1.NodeCache{nodeCache("a", 12*gb, held{name: "r1", phase: v1alpha1.PhaseFetching, bytes: 4 * gb})},
			},
			want: summary{
				Specs: map[string]string{},
				Statuses: map[string]string{
					"team-a/big":  "1/0/1/0 Ready=False/Warming",
					"team-a/next": "0/0/0/0 noRoom=1 Ready=False/NoRoom",
				},
			},
		},
		{
			name: "space the agent preallocated for a fetch is not counted twice",
			w: world{
				nodes:  []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "big", "r1", 4, gpu), cache("team-a", "next", "r2", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 10*gb), revision("r2", 7*gb)},
				// 20 GB free before r1, whose first 8 GB are preallocated and 4 GB fetched: 12 free and 4 reserved. r1
				// needs 2 more, so r2 (7 GB) fits in the 10 left after it.
				ncs: []v1alpha1.NodeCache{reserved(nodeCache("a", 12*gb, held{name: "r1", phase: v1alpha1.PhaseFetching, bytes: 4 * gb}), 4*gb)},
			},
			want: summary{
				Specs: map[string]string{"a": "r1,r2"},
				Statuses: map[string]string{
					"team-a/big":  "1/0/1/0 Ready=False/Warming",
					"team-a/next": "1/0/0/0 Ready=False/Warming",
				},
			},
		},
		{
			name: "a node keeps a revision it holds even once its disk fills",
			w: world{
				nodes:  []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 10*gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", 0, fetching("r1"))},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "1/0/1/0 Ready=False/Warming"},
			},
		},
		{
			name: "the disk reserve is not room",
			w: world{
				// 20% of each node's 1000 GB is reserved, so r1 (10 GB) needs 210 GB free.
				reserve: 20,
				nodes:   []corev1.Node{node("exact", gpu), node("short", gpu), node("enough", gpu)},
				caches:  []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:    []v1alpha1.ModelRevision{revision("r1", 10*gb)},
				ncs:     []v1alpha1.NodeCache{nodeCache("exact", 10*gb), nodeCache("short", 210*gb-1), nodeCache("enough", 210*gb)},
			},
			want: summary{
				Specs:    map[string]string{"enough": "r1"},
				Statuses: map[string]string{"team-a/qwen": "1/0/0/0 noRoom=2 Ready=False/Warming"},
			},
		},
		{
			name: "a node inside the disk reserve keeps what it holds and takes nothing new",
			w: world{
				reserve: 20,
				nodes:   []corev1.Node{node("a", labelled(gpu, "r1"))},
				caches:  []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu), cache("team-a", "next", "r2", 4, gpu)},
				revs:    []v1alpha1.ModelRevision{revision("r1", 100*gb), revision("r2", gb)},
				ncs:     []v1alpha1.NodeCache{nodeCache("a", 50*gb, ready("r1"))},
			},
			want: summary{
				Specs: map[string]string{},
				Statuses: map[string]string{
					"team-a/qwen": "1/1/0/0 Ready=True/Ready",
					"team-a/next": "0/0/0/0 noRoom=1 Ready=False/NoRoom",
				},
			},
		},
		{
			name: "a node without room keeps a cache whose other nodes are all Ready from Ready",
			w: world{
				nodes:  []corev1.Node{node("a", labelled(gpu, "r1")), node("full", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 10*gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1")), nodeCache("full", 9*gb)},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "1/1/0/0 noRoom=1 Ready=False/NoRoom"},
			},
		},
		{
			name: "a node without room beside a failed one leaves the cache Warming, and only nodes that could take a revision count as without room",
			w: world{
				nodes: []corev1.Node{
					node("a", labelled(gpu, "r1")), node("failed", gpu), node("full", gpu),
					unready(node("full-unready", gpu), corev1.ConditionFalse), cordoned(node("full-cordoned", gpu)),
				},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 10*gb)},
				ncs: []v1alpha1.NodeCache{
					nodeCache("a", 100*gb, ready("r1")), nodeCache("failed", 100*gb, failed("r1")), nodeCache("full", 0),
					nodeCache("full-unready", 0), nodeCache("full-cordoned", 0),
				},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "2/1/0/1 noRoom=1 Ready=False/Warming"},
			},
		},
		{
			name: "two caches of one revision share its room, so the second does not count a node the first placed it on",
			w: world{
				nodes:  []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu), cache("team-b", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 10*gb, "team-a", "team-b")},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", 10*gb)},
			},
			want: summary{
				Specs: map[string]string{"a": "r1"},
				Statuses: map[string]string{
					"team-a/qwen": "1/0/0/0 Ready=False/Warming",
					"team-b/qwen": "1/0/0/0 Ready=False/Warming",
				},
			},
		},
		{
			name: "the first wave fills maxConcurrentNodes, in name order",
			w: world{
				nodes:  []corev1.Node{node("e", gpu), node("d", gpu), node("c", gpu), node("b", gpu), node("a", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 2, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
			},
			want: summary{
				Specs:    map[string]string{"a": "r1", "b": "r1"},
				Statuses: map[string]string{"team-a/qwen": "5/0/0/0 Ready=False/Warming"},
			},
		},
		{
			name: "a full wave adds nothing",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", gpu), node("c", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 2, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, fetching("r1")), nodeCache("b", -1, held{name: "r1"})},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "3/0/1/0 Ready=False/Warming"},
			},
		},
		{
			name: "a node turning Ready admits the next one",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", gpu), node("c", gpu), node("d", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 2, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, ready("r1")), nodeCache("b", -1, fetching("r1"))},
			},
			want: summary{
				Specs:    map[string]string{"c": "r1"},
				Labels:   map[string]string{"a": "r1"},
				Statuses: map[string]string{"team-a/qwen": "4/1/1/0 Ready=False/Warming"},
			},
		},
		{
			name: "a failed node holds its slot while no node holds the revision Ready",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, failed("r1"))},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "2/0/0/1 Ready=False/Warming"},
			},
		},
		{
			name: "a failed node keeps the revision and frees its slot once a node holds it Ready",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", gpu), node("c", gpu), node("d", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, failed("r1")), nodeCache("b", -1, ready("r1"))},
			},
			want: summary{
				Specs:    map[string]string{"c": "r1"},
				Labels:   map[string]string{"b": "r1"},
				Statuses: map[string]string{"team-a/qwen": "4/1/0/1 Ready=False/Warming"},
			},
		},
		{
			name: "nodes that make no progress hold no slot, and unready or cordoned nodes get nothing new",
			w: world{
				nodes: []corev1.Node{
					node("a", gpu),
					unready(node("b", gpu), corev1.ConditionFalse),
					node("c", gpu),
					unready(node("d", gpu), corev1.ConditionUnknown),
					cordoned(node("e", gpu)),
					unready(node("f", gpu), ""),
					node("g", gpu),
					node("h", gpu),
					node("i", gpu),
					node("z", gpu),
				},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs: []v1alpha1.NodeCache{
					nodeCache("a", -1, failed("r1")),
					nodeCache("b", -1, fetching("r1")),
					// No agent ever reported on c.
					written(nodeCache("c", -1, held{name: "r1"}), t0.Add(-AgentTimeout)),
					written(nodeCache("d", -1, held{name: "r1"}), t0),
					nodeCache("z", -1, ready("r1")),
				},
			},
			want: summary{
				Specs:    map[string]string{"g": "r1", "h": "r1", "i": "r1"},
				Labels:   map[string]string{"z": "r1"},
				Statuses: map[string]string{"team-a/qwen": "5/1/0/1 silent=1 Ready=False/Warming"},
			},
		},
		{
			name: "a cache is Ready once every node that can take its revision holds it",
			w: world{
				nodes: []corev1.Node{
					node("a", gpu),
					unready(node("b", gpu), corev1.ConditionFalse),
					cordoned(node("c", gpu)),
					node("d", gpu),
					cordoned(node("e", gpu)),
				},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb), revision("r2", gb)},
				ncs: []v1alpha1.NodeCache{
					nodeCache("a", -1, ready("r1")),
					nodeCache("b", -1, fetching("r1")),
					nodeCache("c", -1, fetching("r1")),
					// d's agent reports, but not r1, placed there long ago.
					written(nodeCache("d", 100*gb, held{name: "r1"}, ready("r2")), t0.Add(-time.Hour)),
				},
			},
			want: summary{
				Specs:    map[string]string{"d": "r1"},
				Labels:   map[string]string{"a": "r1"},
				Statuses: map[string]string{"team-a/qwen": "1/1/0/0 silent=1 Ready=True/Ready"},
			},
		},
		{
			name: "an unready node keeps its warming taint and waits for its kubelet",
			w: world{
				nodes:  []corev1.Node{unready(node("a", gpu, WarmingTaint), corev1.ConditionFalse)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "0/0/0/0 Ready=False/NoNodes"},
			},
		},
		{
			name: "every target Ready makes the cache Ready and labels the nodes",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, ready("r1")), nodeCache("b", -1, ready("r1"))},
			},
			want: summary{
				Specs:    map[string]string{},
				Labels:   map[string]string{"a": "r1", "b": "r1"},
				Statuses: map[string]string{"team-a/qwen": "2/2/0/0 Ready=True/Ready"},
			},
		},
		{
			name: "a deleted cache's revision leaves the spec and its label goes",
			w: world{
				nodes: []corev1.Node{node("a", labelled(gpu, "r1"))},
				revs:  []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:   []v1alpha1.NodeCache{nodeCache("a", -1, ready("r1"))},
			},
			want: summary{
				Specs:  map[string]string{"a": ""},
				Labels: map[string]string{"a": ""},
			},
		},
		{
			name: "a cache being deleted places nothing",
			w: world{
				nodes: []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{func() v1alpha1.ModelCache {
					c := cache("team-a", "qwen", "r1", 4, gpu)
					c.DeletionTimestamp = &metav1.Time{Time: t0}
					return c
				}()},
				revs: []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:  []v1alpha1.NodeCache{nodeCache("a", -1, fetching("r1"))},
			},
			want: summary{Specs: map[string]string{"a": ""}},
		},
		{
			name: "two caches sharing a revision put it on a node once",
			w: world{
				nodes: []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{
					cache("team-a", "qwen", "r1", 4, gpu),
					cache("team-b", "qwen", "r1", 4, nil),
				},
				revs: []v1alpha1.ModelRevision{revision("r1", gb, "team-b", "team-a")},
			},
			want: summary{
				Specs: map[string]string{"a": "r1"},
				Statuses: map[string]string{
					"team-a/qwen": "1/0/0/0 Ready=False/Warming",
					"team-b/qwen": "1/0/0/0 Ready=False/Warming",
				},
			},
		},
		{
			name: "a shared revision stays while one of its caches remains",
			w: world{
				nodes:  []corev1.Node{node("a", labelled(gpu, "r1"))},
				caches: []v1alpha1.ModelCache{cache("team-b", "qwen", "r1", 4, nil)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, ready("r1"))},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-b/qwen": "1/1/0/0 Ready=True/Ready"},
			},
		},
		{
			name: "a shared revision's slots in a wave count for both caches",
			w: world{
				nodes: []corev1.Node{node("a", gpu), node("b", gpu), node("c", gpu)},
				caches: []v1alpha1.ModelCache{
					cache("team-a", "qwen", "r1", 1, gpu),
					cache("team-b", "qwen", "r1", 1, gpu),
				},
				revs: []v1alpha1.ModelRevision{revision("r1", gb)},
			},
			want: summary{
				Specs: map[string]string{"a": "r1"},
				Statuses: map[string]string{
					"team-a/qwen": "3/0/0/0 Ready=False/Warming",
					"team-b/qwen": "3/0/0/0 Ready=False/Warming",
				},
			},
		},
		{
			name: "a node that stops matching loses the revision and its label",
			w: world{
				nodes:  []corev1.Node{node("a", labelled(nil, "r1")), node("b", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, ready("r1")), nodeCache("b", -1, ready("r1"))},
			},
			want: summary{
				Specs:    map[string]string{"a": ""},
				Labels:   map[string]string{"a": "", "b": "r1"},
				Statuses: map[string]string{"team-a/qwen": "1/1/0/0 Ready=True/Ready"},
			},
		},
		{
			name: "the warming taint stays while any targeting cache is not Ready",
			w: world{
				nodes: []corev1.Node{node("a", gpu, WarmingTaint)},
				caches: []v1alpha1.ModelCache{
					cache("team-a", "one", "r1", 4, gpu),
					cache("team-a", "two", "r2", 4, gpu),
				},
				revs: []v1alpha1.ModelRevision{revision("r1", gb), revision("r2", gb)},
				ncs:  []v1alpha1.NodeCache{nodeCache("a", -1, ready("r1"), fetching("r2"))},
			},
			want: summary{
				Specs:  map[string]string{},
				Labels: map[string]string{"a": "r1"},
				Statuses: map[string]string{
					"team-a/one": "1/1/0/0 Ready=True/Ready",
					"team-a/two": "1/0/1/0 Ready=False/Warming",
				},
			},
		},
		{
			name: "the warming taint goes once every targeting cache is Ready",
			w: world{
				nodes: []corev1.Node{node("a", gpu, "other", WarmingTaint)},
				caches: []v1alpha1.ModelCache{
					cache("team-a", "one", "r1", 4, gpu),
					cache("team-a", "two", "r2", 4, gpu),
				},
				revs: []v1alpha1.ModelRevision{revision("r1", gb), revision("r2", gb)},
				ncs:  []v1alpha1.NodeCache{nodeCache("a", -1, ready("r1"), ready("r2"))},
			},
			want: summary{
				Specs:   map[string]string{},
				Labels:  map[string]string{"a": "r1,r2"},
				Untaint: []string{"a"},
				Statuses: map[string]string{
					"team-a/one": "1/1/0/0 Ready=True/Ready",
					"team-a/two": "1/1/0/0 Ready=True/Ready",
				},
			},
		},
		{
			name: "the warming taint goes from a node no cache targets",
			w: world{
				nodes:  []corev1.Node{node("cpu", nil, WarmingTaint), node("gpu", gpu, WarmingTaint)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
			},
			want: summary{
				Specs:    map[string]string{"gpu": "r1"},
				Untaint:  []string{"cpu"},
				Statuses: map[string]string{"team-a/qwen": "1/0/0/0 Ready=False/Warming"},
			},
		},
		{
			name: "the warming taint stays on a node waiting for its wave",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", gpu, WarmingTaint)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, fetching("r1"))},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "2/0/1/0 Ready=False/Warming"},
			},
		},
		{
			name: "a cache that is not resolved or not mirrored places nothing and holds no taint",
			w: world{
				nodes: []corev1.Node{node("a", gpu, WarmingTaint)},
				caches: []v1alpha1.ModelCache{
					cache("team-a", "unresolved", "", 4, gpu),
					cache("team-a", "unmirrored", "r1", 4, gpu),
					cache("team-a", "gone", "r9", 4, gpu),
				},
				revs: []v1alpha1.ModelRevision{func() v1alpha1.ModelRevision {
					r := revision("r1", gb)
					r.Status.Mirror = nil
					return r
				}()},
			},
			want: summary{
				Specs:   map[string]string{},
				Untaint: []string{"a"},
				Statuses: map[string]string{
					"team-a/unresolved": "0/0/0/0 Ready=False/Pending",
					"team-a/unmirrored": "0/0/0/0 Ready=False/Pending",
					"team-a/gone":       "0/0/0/0 Ready=False/Pending",
				},
			},
		},
		{
			name: "no matching node leaves the cache not Ready",
			w: world{
				nodes:  []corev1.Node{node("a", nil)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "0/0/0/0 Ready=False/NoNodes"},
			},
		},
		{
			name: "revisions a reported node was given before its report and has not started stay in name order while they fit, whatever the cache order",
			w: world{
				nodes: []corev1.Node{node("new", gpu)},
				caches: []v1alpha1.ModelCache{
					cache("team-a", "a", "r3", 4, gpu), cache("team-a", "b", "r2", 4, gpu), cache("team-a", "c", "r1", 4, gpu),
				},
				revs: []v1alpha1.ModelRevision{revision("r1", 60*gb), revision("r2", 50*gb), revision("r3", 30*gb)},
				// 100 GB of room: r1 takes 60, r2 does not fit in the 40 left, r3 does.
				ncs: []v1alpha1.NodeCache{nodeCache("new", 100*gb, pending("r1"), pending("r2"), pending("r3"))},
			},
			want: summary{
				Specs: map[string]string{"new": "r1,r3"},
				Statuses: map[string]string{
					"team-a/a": "1/0/0/0 Ready=False/Warming",
					"team-a/b": "0/0/0/0 noRoom=1 Ready=False/NoRoom",
					"team-a/c": "1/0/0/0 Ready=False/Warming",
				},
			},
		},
		{
			name: "a revision the agent has started stays without room: fetching, with bytes, or Ready",
			w: world{
				nodes: []corev1.Node{node("a", labelled(gpu, "r3"))},
				caches: []v1alpha1.ModelCache{
					cache("team-a", "fetching", "r1", 4, gpu), cache("team-a", "part", "r2", 4, gpu),
					cache("team-a", "ready", "r3", 4, gpu), cache("team-a", "fresh", "r4", 4, gpu),
				},
				revs: []v1alpha1.ModelRevision{revision("r1", 60*gb), revision("r2", 60*gb), revision("r3", 60*gb), revision("r4", 60*gb)},
				// A fetch that began and has no bytes yet, one that stopped at the agent's floor with some, and Ready.
				ncs: []v1alpha1.NodeCache{nodeCache("a", 0, fetching("r1"), held{name: "r2", phase: v1alpha1.PhaseFailed, bytes: 5 * gb}, ready("r3"), pending("r4"))},
			},
			want: summary{
				Specs: map[string]string{"a": "r1,r2,r3"},
				Statuses: map[string]string{
					"team-a/fetching": "1/0/1/0 Ready=False/Warming",
					"team-a/part":     "1/0/0/1 Ready=False/Warming",
					"team-a/ready":    "1/1/0/0 Ready=True/Ready",
					"team-a/fresh":    "0/0/0/0 noRoom=1 Ready=False/NoRoom",
				},
			},
		},
		{
			name: "a node whose agent has not reported its disk keeps every revision it was given",
			w: world{
				nodes:  []corev1.Node{node("new", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "one", "r1", 4, gpu), cache("team-a", "two", "r2", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 600*gb), revision("r2", 600*gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("new", -1, held{name: "r1"}, held{name: "r2"})},
			},
			want: summary{
				Specs: map[string]string{},
				Statuses: map[string]string{
					"team-a/one": "1/0/0/0 Ready=False/Warming",
					"team-a/two": "1/0/0/0 Ready=False/Warming",
				},
			},
		},
		{
			name: "a revision whose ModelRevision is missing has no size, and stays on a node without room",
			w: world{
				reserve: 20,
				nodes:   []corev1.Node{node("a", gpu)},
				caches:  []v1alpha1.ModelCache{cache("team-a", "gone", "r9", 4, gpu)},
				ncs:     []v1alpha1.NodeCache{nodeCache("a", 0, pending("r9"))},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/gone": "0/0/0/0 Ready=False/Pending"},
			},
		},
		{
			name: "a revision that leaves the node anyway and has not started takes no room from one that stays",
			w: world{
				nodes:  []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "stays", "r2", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 60*gb), revision("r2", 60*gb)},
				// r1's cache is gone.
				ncs: []v1alpha1.NodeCache{nodeCache("a", 60*gb, pending("r1"), pending("r2"))},
			},
			want: summary{
				Specs:    map[string]string{"a": "r2"},
				Statuses: map[string]string{"team-a/stays": "1/0/0/0 Ready=False/Warming"},
			},
		},
		{
			name: "a revision that leaves a node for room frees its slot in the wave",
			w: world{
				nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", 60*gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", 10*gb, pending("r1"))},
			},
			want: summary{
				Specs:    map[string]string{"a": "", "b": "r1"},
				Statuses: map[string]string{"team-a/qwen": "1/0/0/0 noRoom=1 Ready=False/Warming"},
			},
		},
		{
			name: "a revision of a cache that waits for its source leaves a node without room it has not started on",
			w: world{
				nodes:  []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs: []v1alpha1.ModelRevision{func() v1alpha1.ModelRevision {
					r := revision("r1", 60*gb)
					r.Status.Mirror = nil
					return r
				}()},
				ncs: []v1alpha1.NodeCache{nodeCache("a", 10*gb, pending("r1"))},
			},
			want: summary{
				Specs:    map[string]string{"a": ""},
				Statuses: map[string]string{"team-a/qwen": "0/0/0/0 Ready=False/Pending"},
			},
		},
		{
			name: "a node being deleted gets no writes",
			w: world{
				nodes: []corev1.Node{func() corev1.Node {
					n := node("a", labelled(gpu, "r1"), WarmingTaint)
					n.DeletionTimestamp = &metav1.Time{Time: t0}
					return n
				}()},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", -1, ready("r1"))},
			},
			want: summary{
				Specs:    map[string]string{},
				Statuses: map[string]string{"team-a/qwen": "0/0/0/0 Ready=False/NoNodes"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := summarize(tc.w.plan())
			if tc.want.Specs == nil {
				tc.want.Specs = map[string]string{}
			}
			if tc.want.Labels == nil {
				tc.want.Labels = map[string]string{}
			}
			if tc.want.Statuses == nil {
				tc.want.Statuses = map[string]string{}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// A revision with no status yet holds its slot for AgentTimeout after placement wrote it, and Plan asks to run again
// when that ends.
func TestAgentTimeout(t *testing.T) {
	w := world{
		nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
		ncs: []v1alpha1.NodeCache{
			written(nodeCache("a", 100*gb, held{name: "r1"}), t0.Add(-time.Minute)),
			// Written long ago: a revision placed there now still counts while its agent has not seen it.
			written(nodeCache("b", 100*gb), t0.Add(-time.Hour)),
		},
	}
	ch := w.plan()
	if s := summarize(ch); len(s.Specs) != 0 || s.Statuses["team-a/qwen"] != "2/0/0/0 Ready=False/Warming" {
		t.Errorf("got %+v, want a holding the slot", s)
	}
	if want := AgentTimeout - time.Minute; ch.Recheck != want {
		t.Errorf("Recheck = %v, want %v", ch.Recheck, want)
	}

	ch = w.planAt(t0.Add(AgentTimeout))
	if s := summarize(ch); s.Specs["b"] != "r1" || s.Statuses["team-a/qwen"] != "1/0/0/0 silent=1 Ready=False/Warming" {
		t.Errorf("after the timeout got %+v, want b placed and a counted as silent", s)
	}
	if ch.Recheck != 0 {
		t.Errorf("Recheck = %v after the timeout, want 0", ch.Recheck)
	}
}

// Whether a node counts for a revision at a time, so is in its status.nodes and may hold a slot in its wave.
func TestANodeCountsForARevision(t *testing.T) {
	long, recent := t0.Add(-AgentTimeout), t0.Add(-time.Minute)
	unplaced := nodeCache("a", 100*gb, held{name: "r1"})
	unplaced.Annotations = nil
	for _, tc := range []struct {
		name   string
		node   corev1.Node
		nc     []v1alpha1.NodeCache
		counts bool
	}{
		{"reported, placed long ago", node("a", gpu), []v1alpha1.NodeCache{written(nodeCache("a", 100*gb, fetching("r1")), long)}, true},
		{"unreported, placed less than AgentTimeout ago", node("a", gpu), []v1alpha1.NodeCache{written(nodeCache("a", 100*gb, held{name: "r1"}), recent)}, true},
		{"unreported, placed AgentTimeout ago", node("a", gpu), []v1alpha1.NodeCache{written(nodeCache("a", 100*gb, held{name: "r1"}), long)}, false},
		{
			"unreported, placed AgentTimeout ago, with another revision placed since", node("a", gpu),
			[]v1alpha1.NodeCache{placedAt(written(nodeCache("a", 100*gb, held{name: "r1"}, held{name: "r2"}), long), "r2", recent)}, false,
		},
		{
			"unreported, placed less than AgentTimeout ago, with another revision placed long before", node("a", gpu),
			[]v1alpha1.NodeCache{placedAt(written(nodeCache("a", 100*gb, held{name: "r1"}, held{name: "r2"}), long), "r1", recent)}, true,
		},
		{"unreported, with no placement time, as placed by a version that kept none", node("a", gpu), []v1alpha1.NodeCache{unplaced}, true},
		{"placed in this plan", node("a", gpu), []v1alpha1.NodeCache{written(nodeCache("a", 100*gb), long)}, true},
		{"placed in this plan, with no NodeCache yet", node("a", gpu), nil, true},
		{"reported, kubelet not Ready", unready(node("a", gpu), corev1.ConditionFalse), []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1"))}, false},
		{"reported, cordoned", cordoned(node("a", gpu)), []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1"))}, false},
		{"no status since its NodeCache was created less than AgentTimeout ago", node("a", gpu), []v1alpha1.NodeCache{written(nodeCache("a", -1), recent)}, true},
		{"no status since its NodeCache was created AgentTimeout ago", node("a", gpu), []v1alpha1.NodeCache{written(nodeCache("a", -1), long)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := world{
				nodes:  []corev1.Node{tc.node},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    tc.nc,
			}
			ch := w.plan()
			if got := ch.Statuses[0].Nodes.Desired == 1; got != tc.counts {
				t.Errorf("counts = %v, want %v (status %+v)", got, tc.counts, ch.Statuses[0].Nodes)
			}
		})
	}
}

// A NodeCache placed by a version that kept no placement times gets them once, as of the first plan that reads it.
func TestPlacementTimesAreAddedOnce(t *testing.T) {
	nc := nodeCache("a", 100*gb, ready("r1"))
	nc.Annotations = nil
	w := world{
		nodes:  []corev1.Node{node("a", labelled(gpu, "r1"))},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
		ncs:    []v1alpha1.NodeCache{nc},
	}
	ch := w.reconcile(t, t0)
	want := []NodeCacheSpec{{Node: "a", NodeUID: "uid-a", Revisions: nc.Spec.Revisions, Placed: map[string]time.Time{"r1": t0}}}
	if !reflect.DeepEqual(ch.NodeCaches, want) {
		t.Errorf("NodeCaches = %+v, want %+v", ch.NodeCaches, want)
	}
	if ch := w.reconcile(t, t0.Add(time.Hour)); len(ch.NodeCaches) != 0 {
		t.Errorf("NodeCaches = %+v once the times are kept, want none", ch.NodeCaches)
	}
}

// reconcile runs Plan at now and stores its writes in w as the API server would: each NodeCache as the reconciler
// applies it, with the time of placement's managedFields entry moved to now when what placement owns changed, and each
// cache's placement status.
func (w *world) reconcile(t *testing.T, now time.Time) Changes {
	t.Helper()
	ch := w.planAt(now)
	for _, s := range ch.NodeCaches {
		b, err := json.Marshal(nodeCacheApply(s))
		if err != nil {
			t.Fatal(err)
		}
		var applied v1alpha1.NodeCache
		if err := json.Unmarshal(b, &applied); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(w.ncs, func(nc v1alpha1.NodeCache) bool { return nc.Name == s.Node })
		if i < 0 {
			w.ncs = append(w.ncs, v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: s.Node, CreationTimestamp: metav1.NewTime(now)}})
			i = len(w.ncs) - 1
		}
		nc := &w.ncs[i]
		if reflect.DeepEqual(nc.Spec.Revisions, applied.Spec.Revisions) && maps.Equal(nc.Annotations, applied.Annotations) &&
			slices.EqualFunc(nc.Spec.Images, applied.Spec.Images, sameImage) {
			continue
		}
		nc.Spec.Revisions, nc.Annotations, nc.Spec.Images = applied.Spec.Revisions, applied.Annotations, applied.Spec.Images
		nc.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: FieldManager, Operation: metav1.ManagedFieldsOperationApply, Time: &metav1.Time{Time: now}}}
	}
	for _, s := range ch.Statuses {
		i := slices.IndexFunc(w.caches, func(c v1alpha1.ModelCache) bool { return c.Namespace == s.Namespace && c.Name == s.Name })
		c := &w.caches[i]
		c.Status.Nodes, c.Status.ReadyAt, c.Status.Conditions = s.Nodes, s.ReadyAt, []metav1.Condition{s.Ready}
		for _, cond := range []*metav1.Condition{s.CompileCache, s.Images} {
			if cond != nil {
				c.Status.Conditions = append(c.Status.Conditions, *cond)
			}
		}
	}
	return ch
}

// report has node's agent write revs as its status, and 100 GB free.
func (w *world) report(node string, revs ...held) { w.reportFree(node, 100*gb, revs...) }

// reportFree has node's agent write revs as its status, and free bytes of its 1000 GB disk.
func (w *world) reportFree(node string, free int64, revs ...held) {
	i := slices.IndexFunc(w.ncs, func(nc v1alpha1.NodeCache) bool { return nc.Name == node })
	w.ncs[i].Status = nodeCache(node, free, revs...).Status
}

// A node whose agent stopped keeps the revisions placed there, and leaves a revision's count and wave once its agent
// has not reported it for AgentTimeout. Placement writing the node's NodeCache again, for another cache, does not bring
// the node back into the first cache's count, so that cache stays Ready.
func TestATimedOutRevisionStaysOutWhenItsNodeCacheIsWrittenAgain(t *testing.T) {
	w := world{
		nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb), revision("r2", gb)},
		// a's agent reported its disk an hour ago, then stopped.
		ncs: []v1alpha1.NodeCache{written(nodeCache("a", 100*gb), t0.Add(-time.Hour))},
	}
	now := t0
	if s := summarize(w.reconcile(t, now)); s.Specs["a"] != "r1" {
		t.Fatalf("got %+v, want r1 placed on a", s)
	}
	now = now.Add(AgentTimeout)
	if s := summarize(w.reconcile(t, now)); s.Specs["b"] != "r1" {
		t.Fatalf("after r1's timeout on a got %+v, want r1 placed on b", s)
	}
	w.report("b", ready("r1"))
	now = now.Add(time.Minute)
	if s := summarize(w.reconcile(t, now)); s.Statuses["team-a/qwen"] != "1/1/0/0 silent=1 Ready=True/Ready" {
		t.Fatalf("with r1 Ready on b got %+v, want qwen Ready on b, and a silent", s)
	}

	w.caches = append(w.caches, cache("team-a", "later", "r2", 1, gpu))
	if s := summarize(w.reconcile(t, now)); s.Specs["a"] != "r1,r2" {
		t.Fatalf("got %+v, want r2 placed on a", s)
	}
	now = now.Add(time.Minute)
	if got, ok := summarize(w.reconcile(t, now)).Statuses["team-a/qwen"]; ok {
		t.Errorf("after placement wrote r2 to a, qwen's status became %s, want it to stay 1/1/0/0 silent=1 Ready=True/Ready", got)
	}
}

// A revision's time to be reported starts when placement puts it on the node. Placing another revision there later
// does not extend it, so a cache's wave moves past a stopped agent AgentTimeout after it reached it.
func TestALaterPlacementDoesNotExtendARevisionsTimeout(t *testing.T) {
	w := world{
		nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb), revision("r2", gb)},
		ncs:    []v1alpha1.NodeCache{written(nodeCache("a", 100*gb), t0.Add(-time.Hour))},
	}
	w.reconcile(t, t0)
	w.caches = append(w.caches, cache("team-a", "later", "r2", 1, gpu))
	if s := summarize(w.reconcile(t, t0.Add(3*time.Minute))); s.Specs["a"] != "r1,r2" {
		t.Fatalf("got %+v, want r2 placed on a", s)
	}

	ch := w.reconcile(t, t0.Add(AgentTimeout))
	if s := summarize(ch); !maps.Equal(s.Specs, map[string]string{"b": "r1"}) {
		t.Errorf("at r1's timeout on a got specs %v, want r1 placed on b, and r2 left on a until its own timeout", s.Specs)
	}
	if want := 3 * time.Minute; ch.Recheck != want {
		t.Errorf("Recheck = %v, want %v, when r2's timeout on a ends", ch.Recheck, want)
	}
	if s := summarize(w.reconcile(t, t0.Add(3*time.Minute+AgentTimeout))); s.Specs["b"] != "r1,r2" {
		t.Errorf("at r2's timeout on a got %+v, want r2 placed on b", s)
	}
}

// An agent that comes back before its revisions time out keeps their slots: no other node gets them.
func TestAnAgentBackWithinTheTimeoutKeepsItsSlots(t *testing.T) {
	w := world{
		nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 1, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb), revision("r2", gb)},
		ncs:    []v1alpha1.NodeCache{written(nodeCache("a", 100*gb), t0.Add(-time.Hour))},
	}
	w.reconcile(t, t0)
	w.caches = append(w.caches, cache("team-a", "later", "r2", 1, gpu))
	w.reconcile(t, t0.Add(2*time.Minute))
	w.report("a", fetching("r1"), fetching("r2"))

	ch := w.reconcile(t, t0.Add(2*time.Minute+AgentTimeout+time.Minute))
	if s := summarize(ch); len(s.Specs) != 0 {
		t.Errorf("got specs %v, want none: a keeps both slots", s.Specs)
	}
	for _, c := range w.caches {
		if want := (v1alpha1.NodeCounts{Desired: 2, Fetching: 1}); c.Status.Nodes != want {
			t.Errorf("%s counts %+v, want %+v: a fetching, b waiting", c.Name, c.Status.Nodes, want)
		}
	}
	if ch.Recheck != 0 {
		t.Errorf("Recheck = %v, want 0: the agent reported every revision", ch.Recheck)
	}
}

const oneSilent = "; 1 matching node is not counted, as its agent has not reported within 5m0s"

// A Ready, uncordoned node that placement leaves out of a cache's count only because its agent has not reported counts
// in silent, and the Ready message says so. It does not keep the cache from Ready, and nothing else changes: b gets
// nothing new.
func TestASilentNodeIsCountedApart(t *testing.T) {
	long, recent := t0.Add(-AgentTimeout), t0.Add(-time.Minute)
	for _, tc := range []struct {
		name   string
		node   corev1.Node
		nc     v1alpha1.NodeCache
		status string
	}{
		{"no status since its NodeCache was created AgentTimeout ago, r1 in its spec", node("b", gpu),
			written(nodeCache("b", -1, held{name: "r1"}), long), "1/1/0/0 silent=1 Ready=True/Ready"},
		{"no status since its NodeCache was created AgentTimeout ago, r1 not placed", node("b", gpu),
			written(nodeCache("b", -1), long), "1/1/0/0 silent=1 Ready=True/Ready"},
		{"r1 not reported AgentTimeout after placement", node("b", gpu),
			written(nodeCache("b", 100*gb, held{name: "r1"}), long), "1/1/0/0 silent=1 Ready=True/Ready"},
		{"r1 not reported, placed less than AgentTimeout ago", node("b", gpu),
			written(nodeCache("b", 100*gb, held{name: "r1"}), recent), "2/1/0/0 Ready=False/Warming"},
		{"no status, kubelet not Ready", unready(node("b", gpu), corev1.ConditionFalse),
			written(nodeCache("b", -1, held{name: "r1"}), long), "1/1/0/0 Ready=True/Ready"},
		{"no status, cordoned", cordoned(node("b", gpu)),
			written(nodeCache("b", -1, held{name: "r1"}), long), "1/1/0/0 Ready=True/Ready"},
		{"r1 Ready, then its agent stopped", node("b", gpu),
			written(nodeCache("b", 100*gb, ready("r1")), long), "2/2/0/0 Ready=True/Ready"},
		{"r1 Fetching, then its agent stopped", node("b", gpu),
			written(nodeCache("b", 100*gb, fetching("r1")), long), "2/1/1/0 Ready=False/Warming"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := world{
				nodes:  []corev1.Node{node("a", labelled(gpu, "r1")), tc.node},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:    []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1")), tc.nc},
			}
			ch := w.plan()
			s := summarize(ch)
			if s.Statuses["team-a/qwen"] != tc.status || len(s.Specs) != 0 {
				t.Errorf("got %+v, want status %s and no NodeCache write", s, tc.status)
			}
			msg := ch.Statuses[0].Ready.Message
			if silent := strings.Contains(tc.status, "silent=1"); strings.HasSuffix(msg, oneSilent) != silent || !silent && strings.Contains(msg, "not counted") {
				t.Errorf("Ready message %q, want it to name the silent node: %v", msg, silent)
			}
		})
	}
}

// With every matching node silent, the cache has no node to count, says NoNodes, and names the silent nodes.
func TestOnlySilentNodesMatch(t *testing.T) {
	long := t0.Add(-AgentTimeout)
	w := world{
		nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
		ncs:    []v1alpha1.NodeCache{written(nodeCache("a", -1), long), written(nodeCache("b", 100*gb, held{name: "r1"}), long)},
	}
	ch := w.plan()
	if s := summarize(ch); s.Statuses["team-a/qwen"] != "0/0/0/0 silent=2 Ready=False/NoNodes" || len(s.Specs) != 0 {
		t.Errorf("got %+v, want both nodes silent, NoNodes, and no NodeCache write", s)
	}
	want := "no Ready, uncordoned node with a reporting agent matches placement.nodeSelector; 2 matching nodes are not counted, as their agents have not reported within 5m0s"
	if got := ch.Statuses[0].Ready.Message; got != want {
		t.Errorf("Ready message %q, want %q", got, want)
	}
}

// A cache whose revision nodes cannot fetch yet counts the nodes that list it, so a silent one among them is silent,
// and an unready one is not.
func TestASilentNodeOfAPendingCache(t *testing.T) {
	rev := revision("r1", gb)
	rev.Status.Mirror = nil
	long := t0.Add(-AgentTimeout)
	w := world{
		nodes:  []corev1.Node{node("a", gpu), unready(node("b", gpu), corev1.ConditionFalse)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{rev},
		ncs:    []v1alpha1.NodeCache{written(nodeCache("a", 100*gb, held{name: "r1"}), long), written(nodeCache("b", 100*gb, held{name: "r1"}), long)},
	}
	ch := w.plan()
	if s := summarize(ch); s.Statuses["team-a/qwen"] != "0/0/0/0 silent=1 Ready=False/Pending" {
		t.Errorf("got %+v, want a silent, and Pending", s)
	}
	if got, want := ch.Statuses[0].Ready.Message, "waiting for ModelRevision r1 to be mirrored"+oneSilent; got != want {
		t.Errorf("Ready message %q, want %q", got, want)
	}
}

// Placement runs again when a node's time to report ends, so the node turns silent with no other event. A plan that
// changes nothing then writes nothing, and the node leaves silent once its agent reports.
func TestASilentNodeTurnsSilentAtTheTimeoutAndLeavesWhenItReports(t *testing.T) {
	w := world{
		nodes:  []corev1.Node{node("a", labelled(gpu, "r1")), node("b", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb)},
		ncs:    []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1")), written(nodeCache("b", 100*gb, held{name: "r1"}), t0.Add(-time.Minute))},
	}
	ch := w.reconcile(t, t0)
	if s := summarize(ch); s.Statuses["team-a/qwen"] != "2/1/0/0 Ready=False/Warming" {
		t.Fatalf("got %+v, want b counted while it has time to report", s)
	}
	if want := AgentTimeout - time.Minute; ch.Recheck != want {
		t.Fatalf("Recheck = %v, want %v, when b's time to report ends", ch.Recheck, want)
	}

	at := t0.Add(ch.Recheck)
	ch = w.reconcile(t, at)
	if s := summarize(ch); s.Statuses["team-a/qwen"] != "1/1/0/0 silent=1 Ready=True/Ready" {
		t.Errorf("at the timeout got %+v, want b silent and the cache Ready", s)
	}
	if ch.Recheck != 0 {
		t.Errorf("Recheck = %v after the timeout, want 0", ch.Recheck)
	}
	if got := w.caches[0].Status.Conditions[0].Message; got != "1 of 1 nodes ready, 0 fetching, 0 failed"+oneSilent {
		t.Errorf("Ready message %q, want it to name the silent node", got)
	}
	if ch := w.reconcile(t, at.Add(time.Hour)); writes(ch) != 0 {
		t.Errorf("an hour later got %+v, want no writes", summarize(ch))
	}

	w.report("b", fetching("r1"))
	if s := summarize(w.reconcile(t, at.Add(time.Hour))); s.Statuses["team-a/qwen"] != "2/1/1/0 Ready=False/Warming" {
		t.Errorf("once b reports got %+v, want b counted again and no silent node", s)
	}
	if got := w.caches[0].Status.Conditions[0].Message; strings.Contains(got, "not counted") {
		t.Errorf("Ready message %q once b reports, want no silent node in it", got)
	}
}

func TestLabelCapKeepsTheOldestReady(t *testing.T) {
	var w world
	n := node("a", gpu)
	var holds []held
	for i := range LabelCap + 4 {
		name := fmt.Sprintf("r%02d", i)
		w.caches = append(w.caches, cache("team-a", name, name, 4, gpu))
		w.revs = append(w.revs, revision(name, gb))
		// r00 became Ready last, so it is the one past the cap along with the 3 newest after r16.
		at := t0.Add(time.Duration(i) * time.Minute)
		if i == 0 {
			at = t0.Add(time.Hour)
		}
		holds = append(holds, held{name: name, phase: v1alpha1.PhaseReady, verified: at})
	}
	w.nodes = []corev1.Node{n}
	w.ncs = []v1alpha1.NodeCache{nodeCache("a", -1, holds...)}

	ch := w.plan()
	if len(ch.Labels) != 1 {
		t.Fatalf("%d label changes, want 1", len(ch.Labels))
	}
	var want []string
	for i := 1; i <= LabelCap; i++ {
		want = append(want, fmt.Sprintf("%sr%02d", LabelPrefix, i))
	}
	if got := slices.Sorted(maps.Keys(ch.Labels[0].Labels)); !slices.Equal(got, want) {
		t.Errorf("labels = %v\nwant     %v", got, want)
	}
}

func TestNodeCacheSpecCarriesOwnerAndAuthorizedNamespaces(t *testing.T) {
	w := world{
		nodes:  []corev1.Node{node("a", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb, "team-b", "team-a")},
	}
	ch := w.plan()
	want := []NodeCacheSpec{{Node: "a", NodeUID: "uid-a", Revisions: []v1alpha1.NodeRevision{
		{Name: "r1", AuthorizedNamespaces: []string{"team-a", "team-b"}, Warm: v1alpha1.WarmOnMount, Source: v1alpha1.SourceMirror},
	}, Placed: map[string]time.Time{"r1": t0}}}
	if !reflect.DeepEqual(ch.NodeCaches, want) {
		t.Errorf("NodeCaches = %+v, want %+v", ch.NodeCaches, want)
	}

	// A namespace authorized later rewrites the spec.
	w.ncs = []v1alpha1.NodeCache{{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1alpha1.NodeCacheSpec{Revisions: want[0].Revisions}}}
	w.revs[0].Status.AuthorizedNamespaces = append(w.revs[0].Status.AuthorizedNamespaces, "team-c")
	if ch := w.plan(); len(ch.NodeCaches) != 1 || len(ch.NodeCaches[0].Revisions[0].AuthorizedNamespaces) != 3 {
		t.Errorf("NodeCaches after team-c = %+v, want r1 with 3 namespaces", ch.NodeCaches)
	}
}

// While a bound cache's ModelRevision is missing, as between its deletion and the resolver recreating it, the nodes
// that hold the revision keep their entry for it as it is, and no other node gets it.
func TestAMissingRevisionStaysOnTheNodesThatHoldIt(t *testing.T) {
	r1 := v1alpha1.NodeRevision{Name: "r1", AuthorizedNamespaces: []string{"team-a"}, CompileNamespaces: []string{"team-a"},
		Warm: v1alpha1.WarmNone, Source: v1alpha1.SourceMirror}
	r2 := v1alpha1.NodeRevision{Name: "r2", AuthorizedNamespaces: []string{"team-b"}, Warm: v1alpha1.WarmOnMount, Source: v1alpha1.SourceMirror}
	a := nodeCache("a", 100*gb, ready("r1"), ready("r2"))
	a.Spec.Revisions = []v1alpha1.NodeRevision{r1, r2}
	b := nodeCache("b", 100*gb, ready("r2"))
	b.Spec.Revisions = []v1alpha1.NodeRevision{r2}
	w := world{
		nodes:  []corev1.Node{node("a", labelled(gpu, "r1", "r2")), node("b", labelled(gpu, "r2"))},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu), cache("team-b", "llama", "r2", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r2", gb, "team-b")},
		ncs:    []v1alpha1.NodeCache{a, b},
	}
	ch := w.plan()
	want := summary{
		Specs:  map[string]string{},
		Labels: map[string]string{},
		Statuses: map[string]string{
			"team-a/qwen":  "0/0/0/0 Ready=False/Pending",
			"team-b/llama": "2/2/0/0 Ready=True/Ready",
		},
	}
	if got := summarize(ch); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}

	// A write for another revision carries r1's entry over unchanged, and still adds r1 to no other node.
	w.revs[0].Status.AuthorizedNamespaces = []string{"team-b", "team-c"}
	r2.AuthorizedNamespaces = []string{"team-b", "team-c"}
	wantSpecs := []NodeCacheSpec{
		{Node: "a", NodeUID: "uid-a", Revisions: []v1alpha1.NodeRevision{r1, r2}, Placed: map[string]time.Time{"r1": t0, "r2": t0}},
		{Node: "b", NodeUID: "uid-b", Revisions: []v1alpha1.NodeRevision{r2}, Placed: map[string]time.Time{"r2": t0}},
	}
	if ch := w.plan(); !reflect.DeepEqual(ch.NodeCaches, wantSpecs) {
		t.Errorf("NodeCaches = %+v\nwant %+v", ch.NodeCaches, wantSpecs)
	}
}

// For a while after the origin refuses a cache, the resolver keeps the cache's revision but takes it away from the
// namespace. The node keeps the files, and the spec stops listing the namespace, so the CSI driver refuses new mounts.
func TestANamespaceThatLostAccessKeepsTheFilesButCannotMount(t *testing.T) {
	for _, src := range []v1alpha1.FetchSource{v1alpha1.SourceMirror, v1alpha1.SourceOrigin} {
		t.Run(string(src), func(t *testing.T) {
			rev := revision("r1", gb)
			if src == v1alpha1.SourceOrigin {
				// With no namespace authorized, the controller takes status.origin away.
				rev.Status.Mirror = nil
			}
			nc := nodeCache("a", 100*gb, ready("r1"))
			nc.Spec.Revisions[0].AuthorizedNamespaces = []string{"team-a"}
			nc.Spec.Revisions[0].Source = src
			w := world{src: src, nodes: []corev1.Node{node("a", gpu)}, caches: []v1alpha1.ModelCache{cache("team-a", "llama", "r1", 4, gpu)},
				revs: []v1alpha1.ModelRevision{rev}, ncs: []v1alpha1.NodeCache{nc}}
			want := []NodeCacheSpec{{Node: "a", NodeUID: "uid-a", Revisions: []v1alpha1.NodeRevision{{Name: "r1", Warm: v1alpha1.WarmOnMount, Source: src}},
				Placed: map[string]time.Time{"r1": t0}}}
			if ch := w.plan(); !reflect.DeepEqual(ch.NodeCaches, want) {
				t.Errorf("NodeCaches = %+v, want %+v", ch.NodeCaches, want)
			}
		})
	}
}

// A node warms a revision on mount when any cache that placed it there asks to, since the bytes and the RAM are
// shared, and turning warming off for the last such cache rewrites the spec.
func TestWarmPolicyReachesNodeCache(t *testing.T) {
	withWarm := func(c v1alpha1.ModelCache, p v1alpha1.WarmPolicy) v1alpha1.ModelCache {
		c.Spec.Warm = p
		return c
	}
	warmOf := func(ch Changes) map[string]v1alpha1.WarmPolicy {
		out := map[string]v1alpha1.WarmPolicy{}
		for _, nc := range ch.NodeCaches {
			for _, r := range nc.Revisions {
				out[nc.Node+"/"+r.Name] = r.Warm
			}
		}
		return out
	}
	none, onMount := v1alpha1.WarmNone, v1alpha1.WarmOnMount
	for _, tc := range []struct {
		name   string
		caches []v1alpha1.ModelCache
		want   map[string]v1alpha1.WarmPolicy
	}{
		{"None", []v1alpha1.ModelCache{withWarm(cache("team-a", "qwen", "r1", 4, gpu), none)},
			map[string]v1alpha1.WarmPolicy{"a/r1": none, "b/r1": none}},
		{"OnMount", []v1alpha1.ModelCache{withWarm(cache("team-a", "qwen", "r1", 4, gpu), onMount)},
			map[string]v1alpha1.WarmPolicy{"a/r1": onMount, "b/r1": onMount}},
		{"unset means the CRD default, OnMount", []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
			map[string]v1alpha1.WarmPolicy{"a/r1": onMount, "b/r1": onMount}},
		{"one cache asking is enough", []v1alpha1.ModelCache{
			withWarm(cache("team-a", "qwen", "r1", 4, gpu), none),
			withWarm(cache("team-b", "qwen", "r1", 4, map[string]string{"pool": "b"}), onMount),
		}, map[string]v1alpha1.WarmPolicy{"a/r1": none, "b/r1": onMount}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := world{
				nodes:  []corev1.Node{node("a", gpu), node("b", map[string]string{"gpu": "true", "pool": "b"})},
				caches: tc.caches,
				revs:   []v1alpha1.ModelRevision{revision("r1", gb, "team-a", "team-b")},
			}
			if got := warmOf(w.plan()); !maps.Equal(got, tc.want) {
				t.Errorf("warm = %v, want %v", got, tc.want)
			}
		})
	}

	w := world{
		nodes:  []corev1.Node{node("a", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb, "team-a")},
		ncs:    []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1"))},
	}
	w.ncs[0].Spec.Revisions[0].AuthorizedNamespaces = []string{"team-a"}
	if ch := w.plan(); len(ch.NodeCaches) != 0 {
		t.Fatalf("converged node got a spec write: %+v", ch.NodeCaches)
	}
	w.caches[0].Spec.Warm = none
	if got := warmOf(w.plan()); !maps.Equal(got, map[string]v1alpha1.WarmPolicy{"a/r1": none}) {
		t.Errorf("after warm: None, warm = %v, want a/r1 None", got)
	}
}

// A node without room keeps the cache from Ready, which says so and how many, and does not set readyAt. The cache
// is Ready once room returns on every such node and they hold the revision. Plans over the same input write nothing.
func TestANodeWithoutRoomHoldsReadyUntilRoomReturns(t *testing.T) {
	w := world{
		nodes:  []corev1.Node{node("a", gpu), node("b", gpu), node("c", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", 10*gb)},
		ncs:    []v1alpha1.NodeCache{nodeCache("b", 5*gb), nodeCache("c", 5*gb)},
	}
	now := t0
	step := func(when, want, wantMsg string) {
		t.Helper()
		now = now.Add(time.Minute)
		ch := w.reconcile(t, now)
		if got := summarize(ch).Statuses["team-a/qwen"]; got != want {
			t.Errorf("%s: status %q, want %q", when, got, want)
		}
		if wantMsg != "" && ch.Statuses[0].Ready.Message != wantMsg {
			t.Errorf("%s: message %q, want %q", when, ch.Statuses[0].Ready.Message, wantMsg)
		}
	}

	step("a placed, b and c full", "1/0/0/0 noRoom=2 Ready=False/Warming", "")
	w.report("a", ready("r1"))
	step("a ready", "1/1/0/0 noRoom=2 Ready=False/NoRoom",
		"1 of 1 nodes ready, and 2 matching nodes have no room for 10737418240 bytes above the disk reserve, or for a 65th revision")
	if ch := w.reconcile(t, now.Add(time.Minute)); len(ch.Statuses) != 0 || len(ch.NodeCaches) != 0 {
		t.Errorf("the same input again got statuses %+v and NodeCaches %+v, want none", ch.Statuses, ch.NodeCaches)
	}
	if at := w.caches[0].Status.ReadyAt; at != nil {
		t.Errorf("readyAt = %v while two nodes have no room, want none", at)
	}

	w.report("b")
	step("room on b", "2/1/0/0 noRoom=1 Ready=False/Warming", "")
	w.report("b", ready("r1"))
	step("b ready", "2/2/0/0 noRoom=1 Ready=False/NoRoom",
		"2 of 2 nodes ready, and 1 matching node has no room for 10737418240 bytes above the disk reserve, or for a 65th revision")

	w.report("c")
	step("room on c", "3/2/0/0 Ready=False/Warming", "")
	w.report("c", ready("r1"))
	step("c ready", "3/3/0/0 Ready=True/Ready", "")
	if at := w.caches[0].Status.ReadyAt; at == nil || !at.Time.Equal(now) {
		t.Errorf("readyAt = %v, want %v", at, now)
	}
}

// A node that lists MaxRevisionsPerNode revisions has no room for one more, whatever its disk says.
func TestANodeWithTheMostRevisionsHasNoRoom(t *testing.T) {
	w := world{nodes: []corev1.Node{node("a", gpu)}}
	var hs []held
	for i := range MaxRevisionsPerNode {
		r := fmt.Sprintf("r%02d", i)
		w.caches = append(w.caches, cache("team-a", r, r, 1, gpu))
		w.revs = append(w.revs, revision(r, gb))
		hs = append(hs, ready(r))
	}
	w.ncs = []v1alpha1.NodeCache{nodeCache("a", 900*gb, hs...)}
	w.caches = append(w.caches, cache("team-a", "next", "next", 1, gpu))
	w.revs = append(w.revs, revision("next", gb))
	s := summarize(w.plan())
	if got := s.Statuses["team-a/next"]; got != "0/0/0/0 noRoom=1 Ready=False/NoRoom" {
		t.Errorf("next = %q, want no room on a", got)
	}
	if got := s.Statuses["team-a/r00"]; got != "1/1/0/0 Ready=True/Ready" {
		t.Errorf("r00 = %q, want Ready", got)
	}
}

// writes is how many objects ch writes.
func writes(ch Changes) int {
	return len(ch.NodeCaches) + len(ch.Labels) + len(ch.Untaint) + len(ch.Statuses)
}

// A new node matched by two caches gets both revisions before its agent reports its disk, which holds one. Once the
// agent reports, the node keeps the first revision by name and the other leaves its spec, which then stays put. The
// node loses its warming taint when the first is Ready.
func TestANewNodeKeepsTheFirstRevisionThatFits(t *testing.T) {
	w := world{
		nodes: []corev1.Node{node("new", gpu, WarmingTaint)},
		// The caches sort the other way round from their revisions.
		caches: []v1alpha1.ModelCache{cache("team-a", "alpha", "r2", 4, gpu), cache("team-a", "beta", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", 60*gb), revision("r2", 60*gb)},
	}
	now := t0
	if s := summarize(w.reconcile(t, now)); s.Specs["new"] != "r1,r2" {
		t.Fatalf("got %+v, want both revisions placed on new while its disk is unknown", s)
	}
	now = now.Add(time.Second)
	if ch := w.reconcile(t, now); len(ch.NodeCaches) != 0 {
		t.Fatalf("before its agent reports got NodeCaches %+v, want none", ch.NodeCaches)
	}

	// The agent's first report, while its disk probe holds every fetch back: 100 GB free, room for one.
	w.reportFree("new", 100*gb, pending("r1"), pending("r2"))
	now = now.Add(time.Second)
	ch := w.reconcile(t, now)
	// beta stays 1/0/0/0 Warming.
	want := summary{
		Specs:    map[string]string{"new": "r1"},
		Labels:   map[string]string{},
		Statuses: map[string]string{"team-a/alpha": "0/0/0/0 noRoom=1 Ready=False/NoRoom"},
	}
	if s := summarize(ch); !reflect.DeepEqual(s, want) {
		t.Fatalf("after the report got  %+v\nwant %+v", s, want)
	}
	if placed := ch.NodeCaches[0].Placed; !maps.EqualFunc(placed, map[string]time.Time{"r1": t0}, time.Time.Equal) {
		t.Errorf("placed = %v, want r1's first time alone", placed)
	}
	// The status still lists r2 until the agent writes again.
	for i := range 3 {
		now = now.Add(time.Second)
		if ch := w.reconcile(t, now); writes(ch) != 0 {
			t.Errorf("plan %d over the same input got %+v, want no writes", i+2, summarize(ch))
		}
	}

	w.reportFree("new", 40*gb, ready("r1"))
	now = now.Add(time.Minute)
	want = summary{
		Specs:    map[string]string{},
		Labels:   map[string]string{"new": "r1"},
		Untaint:  []string{"new"},
		Statuses: map[string]string{"team-a/beta": "1/1/0/0 Ready=True/Ready"},
	}
	if s := summarize(w.reconcile(t, now)); !reflect.DeepEqual(s, want) {
		t.Errorf("with r1 Ready got  %+v\nwant %+v", s, want)
	}
}

// A revision the agent has not started leaves the node when a report shows no room for it and comes back through the
// wave when one shows room: one NodeCache write each way, as a report from before a fetch began costs that fetch. A
// revision the agent has started stays through any report.
func TestReportsAcrossTheRoomCostOneWriteEach(t *testing.T) {
	w := world{
		nodes:  []corev1.Node{node("a", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "big", "r1", 4, gpu), cache("team-a", "next", "r2", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", 60*gb), revision("r2", 60*gb)},
		// r1 fetches, and r2 failed before its first byte, as with a 429 from the origin.
		ncs: []v1alpha1.NodeCache{nodeCache("a", 100*gb, fetching("r1"), failed("r2"))},
	}
	now := t0
	nodeWrites := func(when string, want int) {
		t.Helper()
		now = now.Add(time.Second)
		if ch := w.reconcile(t, now); len(ch.NodeCaches) != want {
			t.Errorf("%s: %d NodeCache writes %+v, want %d", when, len(ch.NodeCaches), summarize(ch), want)
		}
	}
	// 100 GB free with r1 and r2 both to come: r1 still takes 60, so r2's 60 do not fit in the 40 left.
	nodeWrites("r2 failed, no room", 1)
	if got := w.ncs[0].Spec.Revisions; len(got) != 1 || got[0].Name != "r1" {
		t.Fatalf("spec %v, want r1 alone", got)
	}
	nodeWrites("the same report again", 0)
	// A report from before the agent saw the drop, with r2's fetch begun as room appeared: r2 is placed again.
	w.reportFree("a", 200*gb, fetching("r1"), held{name: "r2", phase: v1alpha1.PhaseFetching, bytes: gb})
	nodeWrites("room for r2", 1)
	if at := w.ncs[0].Annotations[v1alpha1.PlacedAnnotationPrefix+"r2"]; at != now.Format(time.RFC3339) {
		t.Errorf("r2 placed at %q, want %s: its time starts again", at, now.Format(time.RFC3339))
	}
	nodeWrites("the same report again", 0)
	// r2 has bytes now, so a disk that fills keeps it.
	w.reportFree("a", 0, fetching("r1"), held{name: "r2", phase: v1alpha1.PhaseFailed, bytes: gb})
	nodeWrites("no room, r2 with bytes", 0)
}

// Of fresh revisions that do not all fit, the first by name stay, whatever order the plan meets them in.
func TestTheFirstFreshRevisionsByNameStay(t *testing.T) {
	w := world{nodes: []corev1.Node{node("a", gpu)}}
	var hs []held
	for i := range 8 {
		r := fmt.Sprintf("r%d", i)
		w.caches = append(w.caches, cache("team-a", fmt.Sprintf("c%d", 7-i), r, 1, gpu))
		w.revs = append(w.revs, revision(r, 10*gb))
		hs = append(hs, pending(r))
	}
	w.ncs = []v1alpha1.NodeCache{nodeCache("a", 30*gb, hs...)}
	for range 20 {
		if got := summarize(w.plan()).Specs["a"]; got != "r0,r1,r2" {
			t.Fatalf("spec %q, want r0,r1,r2", got)
		}
	}
}

// A revision that leaves a node for room frees its place among the node's MaxRevisionsPerNode for one that fits.
func TestARevisionThatLeavesForRoomFreesItsPlaceInTheList(t *testing.T) {
	w := world{nodes: []corev1.Node{node("a", gpu)}}
	var hs []held
	for i := range MaxRevisionsPerNode {
		r := fmt.Sprintf("r%02d", i)
		w.caches = append(w.caches, cache("team-a", r, r, 1, gpu))
		size, h := gb, ready(r)
		if i == MaxRevisionsPerNode-1 {
			size, h = 900*gb, pending(r)
		}
		w.revs = append(w.revs, revision(r, size))
		hs = append(hs, h)
	}
	w.ncs = []v1alpha1.NodeCache{nodeCache("a", 100*gb, hs...)}
	w.caches = append(w.caches, cache("team-a", "next", "next", 1, gpu))
	w.revs = append(w.revs, revision("next", gb))
	s := summarize(w.reconcile(t, t0))
	if spec := strings.Split(s.Specs["a"], ","); len(spec) != MaxRevisionsPerNode || slices.Contains(spec, "r63") || !slices.Contains(spec, "next") {
		t.Errorf("spec %v, want r63 gone and next in its place", spec)
	}
	if got := s.Statuses["team-a/r63"]; got != "0/0/0/0 noRoom=1 Ready=False/NoRoom" {
		t.Errorf("r63 = %q, want no room on a", got)
	}
	if ch := w.reconcile(t, t0.Add(time.Second)); len(ch.NodeCaches) != 0 {
		t.Errorf("the next plan got NodeCaches %+v, want none", summarize(ch).Specs)
	}
}

// A cluster that is where the plan wants it gets no writes, so a quiet cluster costs the API server nothing.
func TestConvergedClusterGetsNoWrites(t *testing.T) {
	w := world{
		nodes: []corev1.Node{node("a", labelled(gpu, "r1")), node("b", nil)},
		caches: []v1alpha1.ModelCache{
			cache("team-a", "qwen", "r1", 1, gpu),
			cache("team-a", "later", "r2", 1, gpu),
		},
		revs: []v1alpha1.ModelRevision{revision("r1", gb, "team-a"), revision("r2", gb)},
		ncs: []v1alpha1.NodeCache{
			written(v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: v1alpha1.NodeCacheSpec{Revisions: []v1alpha1.NodeRevision{
				{Name: "r2", Warm: v1alpha1.WarmOnMount, Source: v1alpha1.SourceMirror},
				{Name: "r1", AuthorizedNamespaces: []string{"team-a"}, Warm: v1alpha1.WarmOnMount, Source: v1alpha1.SourceMirror},
			}}}, t0),
		},
	}
	w.ncs[0].Status.Revisions = []v1alpha1.NodeRevisionStatus{
		{Name: "r1", Phase: v1alpha1.PhaseReady, VerifiedAt: &metav1.Time{Time: t0}},
		{Name: "r2", Phase: v1alpha1.PhaseFetching},
	}
	// Apply the plan's statuses, as the reconciler would, then plan again at a later time.
	for _, s := range w.plan().Statuses {
		i := slices.IndexFunc(w.caches, func(c v1alpha1.ModelCache) bool { return c.Name == s.Name })
		w.caches[i].Status.Nodes = s.Nodes
		w.caches[i].Status.Conditions = []metav1.Condition{s.Ready}
		w.caches[i].Status.ReadyAt = s.ReadyAt
	}
	ch := w.planAt(t0.Add(time.Hour))
	if !reflect.DeepEqual(ch, Changes{}) {
		t.Errorf("a converged cluster got writes: %+v", summarize(ch))
	}
}

// Where nodes fetch from is the controller's one switch. With the mirror, a revision waits for it and its entries
// say Mirror. Without, it goes out once its origin access is in place, and its entries say Origin with the token
// Secret, so an agent never reads the origin for a revision placed for the mirror.
func TestSourceGatesPlacementAndReachesNodeCache(t *testing.T) {
	withOrigin := func(r v1alpha1.ModelRevision, secret string) v1alpha1.ModelRevision {
		r.Status.Origin = &v1alpha1.Origin{CredentialsSecret: secret}
		return r
	}
	unmirrored := func(r v1alpha1.ModelRevision) v1alpha1.ModelRevision {
		r.Status.Mirror = nil
		return r
	}
	entry := func(src v1alpha1.FetchSource, secret string) []v1alpha1.NodeRevision {
		return []v1alpha1.NodeRevision{{Name: "r1", AuthorizedNamespaces: []string{"team-a"}, Warm: v1alpha1.WarmOnMount, Source: src, CredentialsSecret: secret}}
	}
	for _, tc := range []struct {
		name   string
		src    v1alpha1.FetchSource
		rev    v1alpha1.ModelRevision
		want   []v1alpha1.NodeRevision // nil when nothing is placed
		reason string
	}{
		{"origin: a public revision is placed once its origin access is in place", v1alpha1.SourceOrigin,
			withOrigin(unmirrored(revision("r1", gb, "team-a")), ""), entry(v1alpha1.SourceOrigin, ""), ReasonWarming},
		{"origin: a gated revision carries its token Secret", v1alpha1.SourceOrigin,
			withOrigin(unmirrored(revision("r1", gb, "team-a")), "mw-cred-r1"), entry(v1alpha1.SourceOrigin, "mw-cred-r1"), ReasonWarming},
		{"origin: a resolved revision waits for its origin access", v1alpha1.SourceOrigin,
			unmirrored(revision("r1", gb, "team-a")), nil, ReasonPending},
		{"origin: a revision mirrored before is still read from the origin", v1alpha1.SourceOrigin,
			withOrigin(revision("r1", gb, "team-a"), ""), entry(v1alpha1.SourceOrigin, ""), ReasonWarming},
		{"mirror: a revision waits for the mirror whatever its origin access", v1alpha1.SourceMirror,
			withOrigin(unmirrored(revision("r1", gb, "team-a")), "mw-cred-r1"), nil, ReasonPending},
		{"mirror: a mirrored revision is read from the mirror, with no token", v1alpha1.SourceMirror,
			withOrigin(revision("r1", gb, "team-a"), "mw-cred-r1"), entry(v1alpha1.SourceMirror, ""), ReasonWarming},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := world{
				src:    tc.src,
				nodes:  []corev1.Node{node("a", gpu)},
				caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
				revs:   []v1alpha1.ModelRevision{tc.rev},
			}
			ch := w.plan()
			var got []v1alpha1.NodeRevision
			if len(ch.NodeCaches) > 0 {
				got = ch.NodeCaches[0].Revisions
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("NodeCache revisions = %+v, want %+v", got, tc.want)
			}
			if len(ch.Statuses) != 1 || ch.Statuses[0].Ready.Reason != tc.reason {
				t.Errorf("statuses = %+v, want Ready reason %s", ch.Statuses, tc.reason)
			}
		})
	}

	// Turning the mirror off moves a node's entries to the origin, without refetching what it holds.
	w := world{
		src:    v1alpha1.SourceOrigin,
		nodes:  []corev1.Node{node("a", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{withOrigin(revision("r1", gb, "team-a"), "")},
		ncs:    []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1"))},
	}
	w.ncs[0].Spec.Revisions[0].AuthorizedNamespaces = []string{"team-a"}
	ch := w.plan()
	if len(ch.NodeCaches) != 1 || !reflect.DeepEqual(ch.NodeCaches[0].Revisions, entry(v1alpha1.SourceOrigin, "")) {
		t.Errorf("after the mirror went off: %+v, want r1 from the origin", ch.NodeCaches)
	}
	if s := summarize(ch).Statuses["team-a/qwen"]; s != "1/1/0/0 Ready=True/Ready" {
		t.Errorf("status %q, want the node still Ready", s)
	}

	// Turning the mirror on keeps what a node holds, now listed for the mirror, and places nothing new until the
	// revision is mirrored.
	w = world{
		src:    v1alpha1.SourceMirror,
		nodes:  []corev1.Node{node("a", gpu), node("b", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{withOrigin(unmirrored(revision("r1", gb, "team-a")), "")},
		ncs:    []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1"))},
	}
	w.ncs[0].Spec.Revisions[0] = entry(v1alpha1.SourceOrigin, "")[0]
	ch = w.plan()
	if len(ch.NodeCaches) != 1 || ch.NodeCaches[0].Node != "a" || !reflect.DeepEqual(ch.NodeCaches[0].Revisions, entry(v1alpha1.SourceMirror, "")) {
		t.Errorf("after the mirror went on: %+v, want r1 kept on a alone, for the mirror", ch.NodeCaches)
	}
	if s := summarize(ch); s.Statuses["team-a/qwen"] != "1/1/0/0 Ready=False/Pending" || s.Labels["a"] != "r1" {
		t.Errorf("statuses %v, labels %v: want the cache Pending, with a still Ready and labelled", s.Statuses, s.Labels)
	}

	// Turning the mirror off keeps what a node holds before the revision's origin access is in place.
	w = world{
		src:    v1alpha1.SourceOrigin,
		nodes:  []corev1.Node{node("a", gpu)},
		caches: []v1alpha1.ModelCache{cache("team-a", "qwen", "r1", 4, gpu)},
		revs:   []v1alpha1.ModelRevision{revision("r1", gb, "team-a")},
		ncs:    []v1alpha1.NodeCache{nodeCache("a", 100*gb, fetching("r1"))},
	}
	w.ncs[0].Spec.Revisions[0].AuthorizedNamespaces = []string{"team-a"}
	ch = w.plan()
	if len(ch.NodeCaches) != 1 || !reflect.DeepEqual(ch.NodeCaches[0].Revisions, entry(v1alpha1.SourceOrigin, "")) {
		t.Errorf("after the mirror went off: %+v, want r1 kept, from the origin", ch.NodeCaches)
	}
	if len(ch.Statuses) != 1 || ch.Statuses[0].Nodes.Fetching != 1 || !strings.Contains(ch.Statuses[0].Ready.Message, "origin credentials") {
		t.Errorf("statuses %+v, want Pending on the origin credentials, with a fetching", ch.Statuses)
	}
}

// optIn is c with compileCache: Capture, created at t0 plus hour hours.
func optIn(c v1alpha1.ModelCache, hour int) v1alpha1.ModelCache {
	c.Spec.CompileCache = v1alpha1.CompileCacheCapture
	c.CreationTimestamp = metav1.NewTime(t0.Add(time.Duration(hour) * time.Hour))
	return c
}

// compileOf is the compileNamespaces of each revision in the plan's NodeCache specs, by node/revision.
func compileOf(ch Changes) map[string][]string {
	out := map[string][]string{}
	for _, nc := range ch.NodeCaches {
		for _, r := range nc.Revisions {
			out[nc.Node+"/"+r.Name] = r.CompileNamespaces
		}
	}
	return out
}

// compileConditions is the CompileCache condition of each status in the plan, as status/reason, by ns/name. A status
// without one maps to "".
func compileConditions(ch Changes) map[string]string {
	out := map[string]string{}
	for _, s := range ch.Statuses {
		out[s.Namespace+"/"+s.Name] = ""
		if c := s.CompileCache; c != nil {
			out[s.Namespace+"/"+s.Name] = string(c.Status) + "/" + c.Reason
		}
	}
	return out
}

// A namespace keeps compile caches of a revision when one of its caches of that revision says Capture and the
// revision authorizes it. Each revision's list is its own, and a cache waiting for its mirror is told too.
func TestCompileNamespacesSelection(t *testing.T) {
	unmirrored := revision("r3", gb, "team-a")
	unmirrored.Status.Mirror = nil
	w := world{
		nodes: []corev1.Node{node("a", gpu)},
		caches: []v1alpha1.ModelCache{
			optIn(cache("team-a", "qwen", "r1", 4, gpu), 0),
			cache("team-b", "qwen", "r1", 4, gpu),
			cache("team-c", "qwen", "r1", 4, gpu),
			optIn(cache("team-c", "llama", "r1", 4, gpu), 0),
			optIn(cache("team-d", "qwen", "r1", 4, gpu), 0),
			optIn(cache("team-e", "qwen", "r2", 4, gpu), 0),
			optIn(cache("team-a", "pending", "r3", 4, gpu), 0),
		},
		revs: []v1alpha1.ModelRevision{
			revision("r1", gb, "team-c", "team-b", "team-a"),
			revision("r2", gb, "team-e", "team-a"),
			unmirrored,
		},
	}
	ch := w.plan()
	want := map[string][]string{"a/r1": {"team-a", "team-c"}, "a/r2": {"team-e"}}
	if got := compileOf(ch); !reflect.DeepEqual(got, want) {
		t.Errorf("compileNamespaces = %v, want %v", got, want)
	}
	wantConds := map[string]string{
		"team-a/qwen":    "True/" + ReasonEnabled,
		"team-b/qwen":    "",
		"team-c/qwen":    "",
		"team-c/llama":   "True/" + ReasonEnabled,
		"team-d/qwen":    "", // r1 does not authorize team-d, which its Resolved condition says
		"team-e/qwen":    "True/" + ReasonEnabled,
		"team-a/pending": "True/" + ReasonEnabled,
	}
	if got := compileConditions(ch); !maps.Equal(got, wantConds) {
		t.Errorf("CompileCache conditions = %v\nwant %v", got, wantConds)
	}
}

// At most v1alpha1.MaxCompileNamespaces namespaces keep compile caches of one revision. The ones nodes list already
// keep their place, then the earliest by their oldest opted-in cache, then by name. Each cache left out is told why.
func TestCompileNamespacesCap(t *testing.T) {
	namespaces := func(from, to int) []string {
		var out []string
		for i := from; i <= to; i++ {
			out = append(out, fmt.Sprintf("ns-%d", i))
		}
		return out
	}
	// optIns opts in ns-from..ns-to, one cache each, created an hour apart starting at hour.
	optIns := func(from, to, hour int) []v1alpha1.ModelCache {
		var out []v1alpha1.ModelCache
		for i, ns := range namespaces(from, to) {
			out = append(out, optIn(cache(ns, "m", "r1", 4, gpu), hour+i))
		}
		return out
	}
	reversed := func(cs []v1alpha1.ModelCache) []v1alpha1.ModelCache {
		slices.Reverse(cs)
		return cs
	}
	sameHour := func(cs []v1alpha1.ModelCache) []v1alpha1.ModelCache {
		for i := range cs {
			cs[i].CreationTimestamp = metav1.NewTime(t0)
		}
		return cs
	}
	for _, tc := range []struct {
		name    string
		caches  []v1alpha1.ModelCache
		listed  []string // r1's compileNamespaces on node a before the plan
		want    []string
		refused []string // the caches, ns/name, told TooManyNamespaces
	}{
		{"under the cap, every namespace", optIns(1, 8, 0), nil, namespaces(1, 8), nil},
		{"the earliest created first", reversed(optIns(1, 9, 0)), nil, namespaces(1, 8), []string{"ns-9/m"}},
		{"name breaks a tie", sameHour(optIns(1, 9, 0)), nil, namespaces(1, 8), []string{"ns-9/m"}},
		{"a namespace counts from its oldest opted-in cache",
			append(optIns(1, 9, 0), optIn(cache("ns-9", "old", "r1", 4, gpu), -1), cache("ns-8", "older", "r1", 4, gpu)),
			nil, append(namespaces(1, 7), "ns-9"), []string{"ns-8/m"}},
		{"a listed namespace keeps its place against an earlier one",
			append(optIns(1, 8, 0), optIn(cache("ns-0", "m", "r1", 4, gpu), -1)),
			namespaces(1, 8), namespaces(1, 8), []string{"ns-0/m"}},
		{"an opt-out frees a place for the earliest waiting",
			append(optIns(1, 7, 0), cache("ns-8", "m", "r1", 4, gpu), optIn(cache("ns-10", "m", "r1", 4, gpu), 20), optIn(cache("ns-9", "m", "r1", 4, gpu), 10)),
			namespaces(1, 8), append(namespaces(1, 7), "ns-9"), []string{"ns-10/m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nc := nodeCache("a", 100*gb, ready("r1"))
			nc.Spec.Revisions[0].AuthorizedNamespaces = namespaces(0, 10)
			nc.Spec.Revisions[0].CompileNamespaces = tc.listed
			w := world{
				nodes:  []corev1.Node{node("a", labelled(gpu, "r1"))},
				caches: tc.caches,
				revs:   []v1alpha1.ModelRevision{revision("r1", gb, namespaces(0, 10)...)},
				ncs:    []v1alpha1.NodeCache{nc},
			}
			ch := w.plan()
			got, written := compileOf(ch)["a/r1"]
			if !written {
				got = tc.listed
			}
			if want := slices.Sorted(slices.Values(tc.want)); !slices.Equal(got, want) {
				t.Errorf("compileNamespaces = %v (written %t), want %v", got, written, want)
			}
			for _, c := range tc.caches {
				key, got := c.Namespace+"/"+c.Name, compileConditions(ch)[c.Namespace+"/"+c.Name]
				want := "True/" + ReasonEnabled
				switch {
				case c.Spec.CompileCache != v1alpha1.CompileCacheCapture:
					want = ""
				case slices.Contains(tc.refused, key):
					want = "False/" + ReasonTooManyNamespaces
				}
				if got != want {
					t.Errorf("%s: CompileCache = %q, want %q", key, got, want)
				}
			}
		})
	}
}

// Once placement's writes are in, a second plan writes nothing. A cache that opts out loses its CompileCache
// condition, and its namespace leaves the node's compileNamespaces.
func TestCompileCacheConvergesAndOptsOut(t *testing.T) {
	w := world{
		nodes: []corev1.Node{node("a", labelled(gpu, "r1"))},
		caches: []v1alpha1.ModelCache{
			optIn(cache("team-a", "qwen", "r1", 4, gpu), 0),
			cache("team-b", "qwen", "r1", 4, gpu),
		},
		revs: []v1alpha1.ModelRevision{revision("r1", gb, "team-a", "team-b")},
		ncs:  []v1alpha1.NodeCache{nodeCache("a", 100*gb, ready("r1"))},
	}
	// apply writes the plan's specs and statuses as the API server would keep them.
	apply := func(ch Changes) {
		for _, s := range ch.NodeCaches {
			i := slices.IndexFunc(w.ncs, func(nc v1alpha1.NodeCache) bool { return nc.Name == s.Node })
			w.ncs[i].Spec.Revisions = s.Revisions
		}
		for _, s := range ch.Statuses {
			i := slices.IndexFunc(w.caches, func(c v1alpha1.ModelCache) bool { return c.Namespace == s.Namespace && c.Name == s.Name })
			w.caches[i].Status.Nodes, w.caches[i].Status.ReadyAt = s.Nodes, s.ReadyAt
			w.caches[i].Status.Conditions = []metav1.Condition{s.Ready}
			if s.CompileCache != nil {
				w.caches[i].Status.Conditions = append(w.caches[i].Status.Conditions, *s.CompileCache)
			}
		}
	}
	ch := w.plan()
	if got := compileOf(ch)["a/r1"]; !slices.Equal(got, []string{"team-a"}) {
		t.Fatalf("compileNamespaces = %v, want [team-a]", got)
	}
	apply(ch)
	if ch := w.planAt(t0.Add(time.Hour)); !reflect.DeepEqual(ch, Changes{}) {
		t.Errorf("a converged cluster got writes: %+v", ch)
	}

	w.caches[0].Spec.CompileCache = v1alpha1.CompileCacheNone
	ch = w.plan()
	if got, ok := compileOf(ch)["a/r1"]; !ok || got != nil {
		t.Errorf("after the opt-out, compileNamespaces = %v (written %t), want none written", got, ok)
	}
	if got := compileConditions(ch); !maps.Equal(got, map[string]string{"team-a/qwen": ""}) {
		t.Errorf("after the opt-out, CompileCache conditions = %v, want team-a/qwen rewritten without one", got)
	}
}

func image(i int) v1alpha1.ImageRef {
	return v1alpha1.ImageRef(fmt.Sprintf("registry.example.com/engine@sha256:%064x", i))
}

// withImages has c list refs, and says it was created at.
func withImages(c v1alpha1.ModelCache, at time.Time, refs ...v1alpha1.ImageRef) v1alpha1.ModelCache {
	c.CreationTimestamp = metav1.NewTime(at)
	c.Spec.Images = refs
	return c
}

// listed has nc list ref, placed at, with the agent's phase for it, none when phase is empty.
func listed(nc v1alpha1.NodeCache, ref v1alpha1.ImageRef, at time.Time, phase v1alpha1.ImagePhase) v1alpha1.NodeCache {
	nc.Spec.Images = append(slices.Clone(nc.Spec.Images), v1alpha1.NodeImage{Ref: ref, PlacedAt: metav1.NewTime(at)})
	if phase != "" {
		s := v1alpha1.NodeImageStatus{Ref: ref, Phase: phase}
		if phase == v1alpha1.ImageFailed {
			s.Message = "not Present 15m0s after the reader was created"
		}
		nc.Status.Images = append(slices.Clone(nc.Status.Images), s)
	}
	return nc
}

// refs are the images a NodeCache spec in ch lists for node, and whether ch writes that spec.
func refs(ch Changes, node string) ([]v1alpha1.ImageRef, bool) {
	for _, nc := range ch.NodeCaches {
		if nc.Node == node {
			var out []v1alpha1.ImageRef
			for _, im := range nc.Images {
				out = append(out, im.Ref)
			}
			return out, true
		}
	}
	return nil, false
}

// imagesOf is each cache's Images condition in ch, as "<status>/<reason>", by namespace/name, "none" when it has none.
func imagesOf(ch Changes) map[string]string {
	out := map[string]string{}
	for _, s := range ch.Statuses {
		out[s.Namespace+"/"+s.Name] = "none"
		if s.Images != nil {
			out[s.Namespace+"/"+s.Name] = string(s.Images.Status) + "/" + s.Images.Reason
		}
	}
	return out
}

// A node keeps its warming taint while an image it lists is Pulling, or while its agent has not reported the image for
// AgentTimeout since placement listed it. A Failed or Present image does not keep it, nor does a silent agent past
// AgentTimeout, nor an image listed before image warming was turned off.
func TestImagesKeepTheWarmingTaint(t *testing.T) {
	long, recent := t0.Add(-AgentTimeout), t0.Add(-time.Minute)
	held := nodeCache("a", 100*gb, ready("r1"))
	one := []v1alpha1.ImageRef{image(1)}
	for _, tc := range []struct {
		name      string
		imageWarm bool
		images    []v1alpha1.ImageRef
		nc        v1alpha1.NodeCache
		untaint   bool
		recheck   time.Duration
	}{
		{"Pulling keeps it", true, one, listed(held, image(1), long, v1alpha1.ImagePulling), false, 0},
		{"Present lets it go", true, one, listed(held, image(1), long, v1alpha1.ImagePresent), true, 0},
		{"Failed lets it go", true, one, listed(held, image(1), recent, v1alpha1.ImageFailed), true, 0},
		{"unreported, listed less than AgentTimeout ago, keeps it", true, one, listed(held, image(1), recent, ""), false, AgentTimeout - time.Minute},
		{"unreported, listed AgentTimeout ago, lets it go: the agent is silent", true, one, listed(held, image(1), long, ""), true, 0},
		{"listed in this plan keeps it", true, one, held, false, AgentTimeout},
		{
			"one image Pulling keeps it while the other is Present", true, []v1alpha1.ImageRef{image(1), image(2)},
			listed(listed(held, image(1), long, v1alpha1.ImagePresent), image(2), long, v1alpha1.ImagePulling), false, 0,
		},
		{"with image warming off, a Pulling image keeps nothing", false, one, listed(held, image(1), recent, v1alpha1.ImagePulling), true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := world{
				imageWarm: tc.imageWarm,
				nodes:     []corev1.Node{node("a", labelled(gpu, "r1"), WarmingTaint)},
				caches:    []v1alpha1.ModelCache{withImages(cache("team-a", "qwen", "r1", 4, gpu), t0, tc.images...)},
				revs:      []v1alpha1.ModelRevision{revision("r1", gb)},
				ncs:       []v1alpha1.NodeCache{tc.nc},
			}
			ch := w.plan()
			if got := slices.Contains(ch.Untaint, "a"); got != tc.untaint {
				t.Errorf("untaint = %v, want %v", got, tc.untaint)
			}
			if ch.Recheck != tc.recheck {
				t.Errorf("Recheck = %v, want %v", ch.Recheck, tc.recheck)
			}
		})
	}
}

// Each node lists the images of the caches that target it, each once, and a cache whose images are all listed says
// Enabled. Nodes the cache does not target list none of its images.
func TestTwoCachesShareAnImage(t *testing.T) {
	w := world{
		imageWarm: true,
		nodes:     []corev1.Node{node("a", gpu), node("cpu", nil)},
		caches: []v1alpha1.ModelCache{
			withImages(cache("team-b", "llama", "r2", 4, gpu), t0.Add(time.Minute), image(2), image(3)),
			withImages(cache("team-a", "qwen", "r1", 4, gpu), t0, image(1), image(2)),
		},
		revs: []v1alpha1.ModelRevision{revision("r1", gb), revision("r2", gb)},
	}
	ch := w.plan()
	if got, _ := refs(ch, "a"); !slices.Equal(got, []v1alpha1.ImageRef{image(1), image(2), image(3)}) {
		t.Errorf("a lists %v, want qwen's images then llama's, image 2 once", got)
	}
	if _, ok := refs(ch, "cpu"); ok {
		t.Error("a node no cache targets got a NodeCache")
	}
	for _, nc := range ch.NodeCaches {
		for _, im := range nc.Images {
			if !im.PlacedAt.Equal(&metav1.Time{Time: t0}) {
				t.Errorf("%s placed at %v, want %v", im.Ref, im.PlacedAt, t0)
			}
		}
	}
	if got := imagesOf(ch); !maps.Equal(got, map[string]string{"team-a/qwen": "True/Enabled", "team-b/llama": "True/Enabled"}) {
		t.Errorf("Images conditions %v, want both Enabled", got)
	}
}

// A node lists at most v1alpha1.MaxNodeImages images, those of the caches created first. A cache with an image that
// does not fit on a node it targets says TooManyImages, and the other nodes it targets still list its images.
func TestANinthImageDoesNotFit(t *testing.T) {
	w := world{imageWarm: true, nodes: []corev1.Node{node("a", gpu), node("b", labelled(gpu, "last"))}}
	// c0 is created last, so it is the one whose images do not fit on a.
	for i := range 5 {
		name := fmt.Sprintf("c%d", i)
		created := t0.Add(time.Duration(5-i) * time.Minute)
		if i == 0 {
			created = t0.Add(time.Hour)
		}
		c := withImages(cache("team-a", name, "r"+name, 4, gpu), created, image(2*i), image(2*i+1))
		if i == 0 {
			c.Spec.Placement.NodeSelector = nil
		}
		w.caches = append(w.caches, c)
		w.revs = append(w.revs, revision("r"+name, gb))
	}
	// Only c0 targets b.
	w.nodes[1].Labels = map[string]string{}
	ch := w.plan()
	want := []v1alpha1.ImageRef{image(8), image(9), image(6), image(7), image(4), image(5), image(2), image(3)}
	if got, _ := refs(ch, "a"); !slices.Equal(got, want) {
		t.Errorf("a lists %v\nwant     %v, the 8 images of the caches created first", got, want)
	}
	if got, _ := refs(ch, "b"); !slices.Equal(got, []v1alpha1.ImageRef{image(0), image(1)}) {
		t.Errorf("b lists %v, want c0's images", got)
	}
	conds := map[string]*metav1.Condition{}
	for _, s := range ch.Statuses {
		conds[s.Name] = s.Images
	}
	if c := conds["c0"]; c == nil || c.Reason != ReasonTooManyImages || !strings.HasPrefix(c.Message, "1 of the 2 nodes") {
		t.Errorf("c0 Images = %+v, want TooManyImages on 1 of its 2 nodes", c)
	}
	for _, name := range []string{"c1", "c2", "c3", "c4"} {
		if c := conds[name]; c == nil || c.Status != metav1.ConditionTrue {
			t.Errorf("%s Images = %+v, want True", name, c)
		}
	}
}

// With image warming off, no node lists an image, the images listed before go, and a cache that lists images says
// Disabled. A cache that lists none has no Images condition either way.
func TestImageWarmingOff(t *testing.T) {
	w := world{
		nodes: []corev1.Node{node("a", gpu)},
		caches: []v1alpha1.ModelCache{
			withImages(cache("team-a", "qwen", "r1", 4, gpu), t0, image(1)),
			cache("team-a", "plain", "r1", 4, gpu),
			withImages(cache("team-a", "unresolved", "", 4, gpu), t0, image(2)),
		},
		revs: []v1alpha1.ModelRevision{revision("r1", gb)},
		ncs:  []v1alpha1.NodeCache{listed(nodeCache("a", 100*gb, ready("r1")), image(1), t0, v1alpha1.ImagePresent)},
	}
	ch := w.plan()
	if got, ok := refs(ch, "a"); !ok || got != nil {
		t.Errorf("a lists %v (written %v), want its NodeCache written with no image", got, ok)
	}
	want := map[string]string{"team-a/qwen": "False/Disabled", "team-a/plain": "none", "team-a/unresolved": "False/Disabled"}
	if got := imagesOf(ch); !maps.Equal(got, want) {
		t.Errorf("Images conditions %v, want %v", got, want)
	}

	w.imageWarm = true
	ch = w.plan()
	if got, ok := refs(ch, "a"); ok {
		t.Errorf("with image warming on, a is written with %v, want it left listing qwen's image", got)
	}
	want = map[string]string{"team-a/qwen": "True/Enabled", "team-a/plain": "none", "team-a/unresolved": "True/Enabled"}
	if got := imagesOf(ch); !maps.Equal(got, want) {
		t.Errorf("with image warming on, Images conditions %v, want %v", got, want)
	}
}

// A row without placedAt, as an API server whose CRD lacks the field stores it, is not left as it is: placement
// writes the time now, so it holds the taint for AgentTimeout from then, and not for good.
func TestImageRowWithoutPlacementTimeIsRewritten(t *testing.T) {
	nc := nodeCache("a", 100*gb, ready("r1"))
	nc.Spec.Images = []v1alpha1.NodeImage{{Ref: image(1)}}
	w := world{
		imageWarm: true,
		nodes:     []corev1.Node{node("a", labelled(gpu, "r1"), WarmingTaint)},
		caches:    []v1alpha1.ModelCache{withImages(cache("team-a", "qwen", "r1", 4, gpu), t0, image(1))},
		revs:      []v1alpha1.ModelRevision{revision("r1", gb)},
		ncs:       []v1alpha1.NodeCache{nc},
	}
	at := t0.Add(time.Hour)
	ch := w.reconcile(t, at)
	if got, _ := refs(ch, "a"); len(got) != 1 || slices.Contains(ch.Untaint, "a") {
		t.Fatalf("images %v, untaint %v; want the image listed again, and the taint kept for now", got, ch.Untaint)
	}
	if got := w.ncs[0].Spec.Images[0].PlacedAt.Time; !got.Equal(at) {
		t.Errorf("placedAt = %v, want %v", got, at)
	}
	if ch := w.reconcile(t, at.Add(AgentTimeout)); !slices.Contains(ch.Untaint, "a") {
		t.Errorf("AgentTimeout after the rewrite: untaint %v, want a", ch.Untaint)
	}
}

// An image keeps the time placement first listed it on a node while it stays listed, so a node does not wait for it
// again each time placement writes the NodeCache. An image listed again after it left gets a new time.
func TestImagePlacementTimesAreKept(t *testing.T) {
	w := world{
		imageWarm: true,
		nodes:     []corev1.Node{node("a", gpu, WarmingTaint)},
		caches:    []v1alpha1.ModelCache{withImages(cache("team-a", "qwen", "r1", 4, gpu), t0, image(1))},
		revs:      []v1alpha1.ModelRevision{revision("r1", gb), revision("r2", gb)},
	}
	placedAt := func() time.Time {
		t.Helper()
		if len(w.ncs) != 1 || len(w.ncs[0].Spec.Images) != 1 {
			t.Fatalf("NodeCaches %+v, want a with one image", w.ncs)
		}
		return w.ncs[0].Spec.Images[0].PlacedAt.Time
	}
	w.reconcile(t, t0)
	if at := placedAt(); !at.Equal(t0) {
		t.Fatalf("image placed at %v, want %v", at, t0)
	}
	w.report("a", ready("r1"))
	w.caches = append(w.caches, cache("team-a", "later", "r2", 4, gpu))
	if ch := w.reconcile(t, t0.Add(time.Minute)); len(ch.NodeCaches) != 1 {
		t.Fatalf("NodeCaches %+v, want r2 placed on a", ch.NodeCaches)
	}
	if at := placedAt(); !at.Equal(t0) {
		t.Errorf("after placement wrote r2, the image is placed at %v, want %v", at, t0)
	}
	w.report("a", ready("r1"), ready("r2"))
	if ch := w.reconcile(t, t0.Add(AgentTimeout-time.Second)); slices.Contains(ch.Untaint, "a") {
		t.Error("just before AgentTimeout, a lost its taint while its agent has not reported the image")
	}
	if ch := w.reconcile(t, t0.Add(AgentTimeout)); !slices.Contains(ch.Untaint, "a") {
		t.Errorf("AgentTimeout after the image was listed, untaint %v, want a: its agent has not reported the image", ch.Untaint)
	}

	w.caches[0].Spec.Images = nil
	w.reconcile(t, t0.Add(time.Hour))
	if len(w.ncs[0].Spec.Images) != 0 {
		t.Fatalf("a lists %v once no cache lists an image, want none", w.ncs[0].Spec.Images)
	}
	w.caches[0].Spec.Images = []v1alpha1.ImageRef{image(1)}
	w.reconcile(t, t0.Add(2*time.Hour))
	if at := placedAt(); !at.Equal(t0.Add(2 * time.Hour)) {
		t.Errorf("listed again, the image is placed at %v, want %v", at, t0.Add(2*time.Hour))
	}
}

// Once the rows and conditions are written and the agent has reported, a later plan writes nothing.
func TestConvergedImagesGetNoWrites(t *testing.T) {
	w := world{
		imageWarm: true,
		nodes:     []corev1.Node{node("a", gpu)},
		caches:    []v1alpha1.ModelCache{withImages(cache("team-a", "qwen", "r1", 4, gpu), t0, image(1), image(2))},
		revs:      []v1alpha1.ModelRevision{revision("r1", gb)},
	}
	w.reconcile(t, t0)
	w.report("a", ready("r1"))
	w.ncs[0].Status.Images = []v1alpha1.NodeImageStatus{{Ref: image(1), Phase: v1alpha1.ImagePresent, PullSeconds: 3}, {Ref: image(2), Phase: v1alpha1.ImageFailed, Message: "no such image"}}
	w.nodes[0].Labels = labelled(gpu, "r1")
	w.reconcile(t, t0.Add(time.Minute))
	if ch := w.reconcile(t, t0.Add(time.Hour)); !reflect.DeepEqual(ch, Changes{}) {
		t.Errorf("a converged cluster got writes: %+v", ch)
	}
}
