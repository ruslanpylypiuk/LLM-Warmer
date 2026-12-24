// Package placement decides which nodes hold which model revision and pull which images, rolls each cache out in
// waves, sums node progress into ModelCache status, and projects readiness onto node labels and the startup taint.
// Plan makes every choice from the cluster's current objects with no I/O, so a scale harness can drive it without an
// API server.
package placement

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

const (
	// LabelPrefix starts each ready label, rev.modelwarm.io/<revision>=ready. A revision name is a DNS-1123 label,
	// so it is a valid label name as it is.
	LabelPrefix = "rev.modelwarm.io/"
	LabelValue  = "ready"
	// LabelCap is the most ready labels one node carries. Every Node patch reaches every Node watcher.
	LabelCap = 16
	// WarmingTaint is the startup taint (Karpenter startupTaints or a kubelet flag) that keeps pods off a node
	// until every cache placed on it is Ready there. Placement only removes it.
	WarmingTaint = "modelwarm.io/warming"
	// MaxRevisionsPerNode is NodeCache.spec.revisions' MaxItems.
	MaxRevisionsPerNode = 64
	// AgentTimeout is how long a node's agent may take to report a revision or an image placement added to its
	// NodeCache, and to report anything at all once that NodeCache exists. Past it the node is taken to have no
	// working agent: it keeps what it holds, but holds no slot in a wave and counts in status.nodes.silent rather than
	// the other counts, and an image it has not reported no longer keeps its warming taint.
	AgentTimeout = 5 * time.Minute

	ConditionReady = "Ready"
	// ConditionCompileCache says whether a cache that asks for compileCache: Capture has its namespace in its
	// revision's compileNamespaces. A cache that does not ask, or whose namespace the revision does not authorize,
	// has none.
	ConditionCompileCache = "CompileCache"
	// ConditionImages says whether the nodes a cache targets pull its spec.images ahead. A cache that lists no image
	// has none.
	ConditionImages = "Images"

	ReasonReady   = "Ready"
	ReasonWarming = "Warming"
	ReasonNoNodes = "NoNodes"
	// ReasonNoRoom says every counted node is Ready, or none is counted, while some node in status.nodes.noRoom
	// cannot take the revision.
	ReasonNoRoom  = "NoRoom"
	ReasonPending = "Pending"
	// ReasonEnabled says, on CompileCache, that the namespace is in the revision's compileNamespaces, and on Images,
	// that every node the cache targets lists its images.
	ReasonEnabled = "Enabled"
	// ReasonTooManyNamespaces says v1alpha1.MaxCompileNamespaces other namespaces fill the revision's
	// compileNamespaces.
	ReasonTooManyNamespaces = "TooManyNamespaces"
	// ReasonDisabled says the operator has not turned image warming on, so no node lists the cache's images.
	ReasonDisabled = "Disabled"
	// ReasonTooManyImages says some node the cache targets lists v1alpha1.MaxNodeImages images of earlier caches, so
	// it does not list all of this cache's.
	ReasonTooManyImages = "TooManyImages"
)

// NodeCacheSpec is a NodeCache to apply: one a node needs and lacks, or one whose revisions change.
type NodeCacheSpec struct {
	Node      string
	NodeUID   types.UID
	Revisions []v1alpha1.NodeRevision
	// Placed is when placement added each of Revisions, which the NodeCache keeps in its v1alpha1.PlacedAnnotationPrefix
	// annotations.
	Placed map[string]time.Time
	// Images are the images the node pulls ahead, each with when placement listed it.
	Images []v1alpha1.NodeImage
}

// NodeLabels is every ready label a node should carry, given only when that differs from what it carries.
type NodeLabels struct {
	Node   string
	Labels map[string]string
}

// CacheStatus is the part of a ModelCache's status placement owns, given only when it changes.
type CacheStatus struct {
	Namespace, Name string
	Nodes           v1alpha1.NodeCounts
	Ready           metav1.Condition
	// CompileCache and Images are nil when the cache has no such condition.
	CompileCache *metav1.Condition
	Images       *metav1.Condition
	ReadyAt      *metav1.Time
}

// Changes is the writes that bring the cluster to the plan. Empty when it is there already.
type Changes struct {
	NodeCaches []NodeCacheSpec
	Labels     []NodeLabels
	// Untaint names the nodes whose warming taint goes.
	Untaint  []string
	Statuses []CacheStatus
	// Recheck, when not zero, is how soon Plan should run again even if nothing else changes: a node reaches
	// AgentTimeout then.
	Recheck time.Duration
}

type nodeState struct {
	obj  *corev1.Node
	nc   *v1alpha1.NodeCache
	have map[string]bool // revisions in the NodeCache spec now
	want map[string]bool // revisions the plan puts there
	warm map[string]bool // revisions some cache placing them there wants warmed on mount
	stat map[string]v1alpha1.NodeRevisionStatus
	// room is the free bytes left once every revision the node keeps has finished fetching and the disk reserve is set
	// aside, known only once the agent has reported its disk. Until unplace runs, it leaves out fresh.
	room      int64
	roomKnown bool
	// fresh are the revisions in the NodeCache spec the agent has not started, once it has reported its disk.
	fresh []string
	// cold is set when some cache targeting the node is not Ready there yet.
	cold bool
	// up is set when the node's kubelet is Ready and the node is not cordoned.
	up bool
	// placed is when placement added each revision in the NodeCache spec, by its annotation. A revision placed in this
	// plan, or with no annotation, as one placed by a version that kept none, has no time.
	placed map[string]time.Time
	// unheardSince is when the node's NodeCache was created, while its agent has never written its status. Zero
	// otherwise.
	unheardSince time.Time
	// imagePlaced is when placement listed each image in the NodeCache spec, and pulls is the agent's phase of each
	// image it reports.
	imagePlaced map[v1alpha1.ImageRef]time.Time
	pulls       map[v1alpha1.ImageRef]v1alpha1.ImagePhase
	// images are the images the plan lists on the node, in the order placement chose them.
	images []v1alpha1.NodeImage
}

func (n *nodeState) phase(rev string) v1alpha1.RevisionPhase { return n.stat[rev].Phase }

// started says the agent's last report has rev on n with bytes on disk, fetching, or Ready.
func (n *nodeState) started(rev string) bool {
	s := n.stat[rev]
	return s.Bytes > 0 || s.Phase == v1alpha1.PhaseFetching || s.Phase == v1alpha1.PhaseReady
}

// unplace drops from n.want each fresh revision that does not fit on n. A new node is given what matches it before its
// agent reports its disk, so it can be given more than it holds. The room already lacks what the started revisions
// have still to fetch. The fresh ones the node keeps go in name order: one that fits takes its size off the room, and
// one that does not leaves. A revision whose ModelRevision is missing has no size and stays as it is.
func (n *nodeState) unplace(size map[string]int64, revs map[string]*v1alpha1.ModelRevision) {
	slices.Sort(n.fresh)
	for _, r := range n.fresh {
		if !n.want[r] || revs[r] == nil {
			continue
		}
		if size[r] > n.room {
			delete(n.want, r)
			continue
		}
		n.room -= size[r]
	}
}

// clock answers whether AgentTimeout has passed since a time, and remembers the soonest one still to come.
type clock struct{ now, next time.Time }

func (c *clock) passed(since time.Time) bool {
	if since.IsZero() {
		return false
	}
	at := since.Add(AgentTimeout)
	if c.now.Before(at) {
		if c.next.IsZero() || at.Before(c.next) {
			c.next = at
		}
		return false
	}
	return true
}

// placeable says the node may take a revision it does not hold: it is up, and its NodeCache has not gone
// AgentTimeout without a status.
func (n *nodeState) placeable(c *clock) bool { return n.up && !c.passed(n.unheardSince) }

// counts says the node counts in rev's status.nodes: it can take rev, and its agent has reported rev, or placement
// added rev there less than AgentTimeout ago, or in this plan. Placement writing the NodeCache again, for another
// revision or another field, does not restart rev's time.
func (n *nodeState) counts(rev string, c *clock) bool {
	return n.placeable(c) && (n.phase(rev) != "" || !c.passed(n.placed[rev]))
}

// progressing says the node holds a slot in rev's wave: it counts, and its agent is fetching rev or about to, or rev
// failed there while no node has shown that rev's source works (proven).
func (n *nodeState) progressing(rev string, proven bool, c *clock) bool {
	if !n.want[rev] || !n.counts(rev, c) {
		return false
	}
	switch n.phase(rev) {
	case v1alpha1.PhaseReady:
		return false
	case v1alpha1.PhaseFailed:
		return !proven
	}
	return true
}

// Plan returns the writes that place every resolved cache's revision on its nodes, which fetch it from src: the
// regional mirror, or the revision's origin.
//
// A cache places its revision on new nodes once nodes can fetch it from src: once it is mirrored, or once its origin
// access is in place (status.origin, which names its token Secret). Until then the nodes that list it keep it, so
// turning the mirror on or off deletes nothing nodes hold, and the cache is Pending. It targets each node its selector
// matches that holds its revision already or has room for it beyond reservePercent of the node's store filesystem,
// which stays free for the kubelet and containerd when they share it. Unknown free space counts as room, so a new node
// gets every revision that matches it. Once its agent reports the disk, a revision with no bytes there and no fetch
// leaves the node if it does not fit, the first by name kept, and comes back through the wave once room appears. One
// with bytes never leaves for room. A revision goes only to nodes whose kubelet is Ready and that are not cordoned; a
// node that stops being either keeps what it holds. At most rollout.maxConcurrentNodes of a cache's targets are making
// progress on its revision at once, and the next targets, in name order, join as earlier ones stop: they become Ready,
// their kubelet stops being Ready, they are cordoned, or their agent has not reported the revision within AgentTimeout.
// A Failed node stops too once some node holds the revision Ready, so its failure is its own; before that it may be the
// source's (a Hub rate limit, a bad token), and the wave keeps bounding the source's load. Only the targets that can
// take the revision count in status.nodes: Ready, uncordoned nodes whose agent reports, Failed ones included. A Ready,
// uncordoned matching node left out only because its agent has not reported counts in status.nodes.silent, which the
// Ready condition's message names. It does not keep the cache from Ready, so one dead agent cannot hold a cache back
// for good, but it keeps its warming taint. A matching node that could take a revision, but does not hold this one and
// has no room for it or already lists MaxRevisionsPerNode, counts in status.nodes.noRoom instead, and keeps the cache
// from Ready, since a pod of the cache can still land there. A node's NodeCache lists every revision some cache placed
// there, and a revision leaves it once no cache does. The NodeCache stays when its list empties, so the agent deletes
// the files. While a cache's ModelRevision is missing, as until the resolver recreates it, the nodes that list the
// revision keep their entry for it as it is, and no other node gets it.
//
// With imageWarm, each node also lists the images of the caches that target it, those whose revision it holds or gets:
// the earliest cache first, each image once, up to v1alpha1.MaxNodeImages. Its agent pulls them, and the node keeps
// its warming taint while one of them is Pulling, or has not been reported for AgentTimeout since placement listed it.
// A Failed image does not keep it. Without imageWarm no node lists an image, and a cache that lists one says Disabled.
func Plan(src v1alpha1.FetchSource, reservePercent int, imageWarm bool, nodes []corev1.Node, caches []v1alpha1.ModelCache, revisions []v1alpha1.ModelRevision, nodeCaches []v1alpha1.NodeCache, now time.Time) Changes {
	revs := map[string]*v1alpha1.ModelRevision{}
	size := map[string]int64{}
	for i := range revisions {
		r := &revisions[i]
		revs[r.Name] = r
		for _, f := range r.Spec.Files {
			size[r.Name] += f.Size
		}
	}
	ns := make([]*nodeState, 0, len(nodes))
	byName := map[string]*nodeState{}
	for i := range nodes {
		n := &nodeState{obj: &nodes[i], have: map[string]bool{}, want: map[string]bool{}, warm: map[string]bool{}, stat: map[string]v1alpha1.NodeRevisionStatus{}, placed: map[string]time.Time{},
			imagePlaced: map[v1alpha1.ImageRef]time.Time{}, pulls: map[v1alpha1.ImageRef]v1alpha1.ImagePhase{}}
		n.up = kubeletReady(n.obj) && !n.obj.Spec.Unschedulable
		ns = append(ns, n)
		byName[n.obj.Name] = n
	}
	slices.SortFunc(ns, func(a, b *nodeState) int { return cmp.Compare(a.obj.Name, b.obj.Name) })
	// proven holds the revisions some node holds Ready, so their source works.
	proven := map[string]bool{}
	for i := range nodeCaches {
		nc := &nodeCaches[i]
		n := byName[nc.Name]
		if n == nil {
			continue
		}
		n.nc = nc
		if equality.Semantic.DeepEqual(nc.Status, v1alpha1.NodeCacheStatus{}) {
			n.unheardSince = nc.CreationTimestamp.Time
		}
		for _, r := range nc.Spec.Revisions {
			n.have[r.Name] = true
			if at, err := time.Parse(time.RFC3339, nc.Annotations[v1alpha1.PlacedAnnotationPrefix+r.Name]); err == nil {
				n.placed[r.Name] = at
			}
		}
		for _, s := range nc.Status.Revisions {
			n.stat[s.Name] = s
			if s.Phase == v1alpha1.PhaseReady {
				proven[s.Name] = true
			}
		}
		for _, im := range nc.Spec.Images {
			n.imagePlaced[im.Ref] = im.PlacedAt.Time
		}
		for _, s := range nc.Status.Images {
			n.pulls[s.Ref] = s.Phase
		}
		if nc.Status.CapacityBytes > 0 {
			// The agent preallocates the files it fetches, so free space already lacks their unfetched chunks, which
			// the loop below takes away too. Adding them back counts them once.
			n.roomKnown, n.room = true, nc.Status.FreeBytes+nc.Status.ReservedBytes-nc.Status.CapacityBytes*int64(reservePercent)/100
			for r := range n.have {
				switch s := n.stat[r]; {
				case s.Phase == v1alpha1.PhaseReady:
				case n.started(r):
					n.room -= max(0, size[r]-s.Bytes)
				default:
					n.fresh = append(n.fresh, r)
				}
			}
		}
	}

	type placed struct {
		cache *v1alpha1.ModelCache
		rev   string
		// wait says why nodes cannot fetch rev from src yet, or is empty when they can.
		wait    string
		matches []*nodeState
	}
	order := make([]*v1alpha1.ModelCache, 0, len(caches))
	for i := range caches {
		order = append(order, &caches[i])
	}
	slices.SortFunc(order, func(a, b *v1alpha1.ModelCache) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	var ch Changes
	clk := clock{now: now}
	var all []placed
	// results are each cache's placement status but its Images condition, which needs every cache's targets first.
	type result struct {
		cache       *v1alpha1.ModelCache
		counts      v1alpha1.NodeCounts
		st          metav1.ConditionStatus
		reason, msg string
		compile     *metav1.Condition
		matches     []*nodeState
	}
	var results []result
	for _, c := range order {
		if !c.DeletionTimestamp.IsZero() {
			continue
		}
		var matches []*nodeState
		sel := labels.SelectorFromSet(c.Spec.Placement.NodeSelector)
		for _, n := range ns {
			if n.obj.DeletionTimestamp.IsZero() && sel.Matches(labels.Set(n.obj.Labels)) {
				matches = append(matches, n)
				// A node keeps what it holds, whatever its free space says now, while its source is not ready, and
				// while its ModelRevision is missing.
				if n.have[c.Status.ResolvedRevision] {
					n.want[c.Status.ResolvedRevision] = true
				}
			}
		}
		rev := revs[c.Status.ResolvedRevision]
		if why := unbound(c, rev); why != "" {
			results = append(results, result{cache: c, st: metav1.ConditionFalse, reason: ReasonPending, msg: why, matches: matches})
			continue
		}
		all = append(all, placed{cache: c, rev: rev.Name, wait: unfetchable(src, rev), matches: matches})
	}
	// Before any count or wave, so a revision dropped here frees its slot, counts in noRoom, and is not placed again
	// until room appears.
	for _, n := range ns {
		n.unplace(size, revs)
	}
	bound := make([]*v1alpha1.ModelCache, len(all))
	for i, p := range all {
		bound[i] = p.cache
	}
	compile := compileNamespaces(bound, revs, nodeCaches)

	for _, p := range all {
		cc := compileCondition(p.cache, revs[p.rev], compile[p.rev])
		if p.wait != "" {
			var counts v1alpha1.NodeCounts
			for _, n := range p.matches {
				if !n.want[p.rev] {
					continue
				}
				if p.cache.Spec.Warm != v1alpha1.WarmNone {
					n.warm[p.rev] = true
				}
				if !n.counts(p.rev, &clk) {
					if n.up {
						counts.Silent++
					}
					continue
				}
				counts.Desired++
				switch n.phase(p.rev) {
				case v1alpha1.PhaseReady:
					counts.Ready++
				case v1alpha1.PhaseFetching:
					counts.Fetching++
				case v1alpha1.PhaseFailed:
					counts.Failed++
				}
			}
			results = append(results, result{cache: p.cache, counts: counts, st: metav1.ConditionFalse, reason: ReasonPending, msg: p.wait, compile: cc, matches: p.matches})
			continue
		}
		inflight := 0
		for _, n := range p.matches {
			if n.progressing(p.rev, proven[p.rev], &clk) {
				inflight++
			}
		}
		limit := max(1, int(p.cache.Spec.Rollout.MaxConcurrentNodes))
		var counts v1alpha1.NodeCounts
		for _, n := range p.matches {
			if !n.want[p.rev] {
				if !n.placeable(&clk) {
					// It may get the revision once its kubelet is Ready again, or its agent reports: until then it keeps
					// its warming taint.
					if n.up {
						counts.Silent++
					}
					n.cold = true
					continue
				}
				if len(n.want) >= MaxRevisionsPerNode || n.roomKnown && n.room < size[p.rev] {
					counts.NoRoom++
					continue
				}
				if inflight < limit {
					n.want[p.rev] = true
					n.room -= size[p.rev]
					inflight++
				}
			}
			// The bytes and the node's RAM are shared, so one cache asking is enough.
			if n.want[p.rev] && p.cache.Spec.Warm != v1alpha1.WarmNone {
				n.warm[p.rev] = true
			}
			if n.want[p.rev] && !n.counts(p.rev, &clk) {
				// A node that is up counts unless its agent has not reported, which leaves the revision with no phase.
				if n.up {
					counts.Silent++
				}
				if n.phase(p.rev) != v1alpha1.PhaseReady {
					n.cold = true
				}
				continue
			}
			counts.Desired++
			if n.want[p.rev] {
				switch n.phase(p.rev) {
				case v1alpha1.PhaseReady:
					counts.Ready++
					continue
				case v1alpha1.PhaseFetching:
					counts.Fetching++
				case v1alpha1.PhaseFailed:
					counts.Failed++
				}
			}
			n.cold = true
		}
		st, reason, msg := metav1.ConditionFalse, ReasonWarming,
			fmt.Sprintf("%d of %d nodes ready, %d fetching, %d failed", counts.Ready, counts.Desired, counts.Fetching, counts.Failed)
		switch {
		case counts.Ready == counts.Desired && counts.NoRoom > 0:
			nodes := "node has"
			if counts.NoRoom > 1 {
				nodes = "nodes have"
			}
			reason = ReasonNoRoom
			msg = fmt.Sprintf("%d of %d nodes ready, and %d matching %s no room for %d bytes above the disk reserve, or for a %dth revision",
				counts.Ready, counts.Desired, counts.NoRoom, nodes, size[p.rev], MaxRevisionsPerNode+1)
		case counts.Desired == 0:
			reason = ReasonNoNodes
			msg = "no Ready, uncordoned node with a reporting agent matches placement.nodeSelector"
		case counts.Ready == counts.Desired:
			st, reason = metav1.ConditionTrue, ReasonReady
		}
		results = append(results, result{cache: p.cache, counts: counts, st: st, reason: reason, msg: msg, compile: cc, matches: p.matches})
	}

	targets := map[*v1alpha1.ModelCache][]*nodeState{}
	for _, r := range results {
		for _, n := range r.matches {
			if r.cache.Status.ResolvedRevision != "" && n.want[r.cache.Status.ResolvedRevision] {
				targets[r.cache] = append(targets[r.cache], n)
			}
		}
	}
	if imageWarm {
		listImages(order, targets, now)
	}
	for _, r := range results {
		msg := r.msg
		switch s := r.counts.Silent; {
		case s == 1:
			msg += fmt.Sprintf("; 1 matching node is not counted, as its agent has not reported within %s", AgentTimeout)
		case s > 1:
			msg += fmt.Sprintf("; %d matching nodes are not counted, as their agents have not reported within %s", s, AgentTimeout)
		}
		if s, changed := status(r.cache, r.counts, r.st, r.reason, msg, r.compile, imagesCondition(r.cache, imageWarm, targets[r.cache]), now); changed {
			ch.Statuses = append(ch.Statuses, s)
		}
	}

	for _, n := range ns {
		if !n.obj.DeletionTimestamp.IsZero() {
			continue
		}
		want := wantedRevisions(src, n, revs, compile)
		placed := make(map[string]time.Time, len(want))
		for _, r := range want {
			placed[r.Name] = cmp.Or(n.placed[r.Name], now)
		}
		if n.nc == nil && len(want) > 0 || n.nc != nil && (!slices.EqualFunc(want, normalized(n.nc.Spec.Revisions), sameRevision) ||
			!maps.EqualFunc(placed, n.placed, time.Time.Equal) || !slices.EqualFunc(n.images, n.nc.Spec.Images, sameImage)) {
			ch.NodeCaches = append(ch.NodeCaches, NodeCacheSpec{Node: n.obj.Name, NodeUID: n.obj.UID, Revisions: want, Placed: placed, Images: n.images})
		}
		for _, im := range n.images {
			// An image the agent has not reported keeps the taint for AgentTimeout, as a revision keeps its slot.
			if p := n.pulls[im.Ref]; p == v1alpha1.ImagePulling || p == "" && !clk.passed(im.PlacedAt.Time) {
				n.cold = true
			}
		}
		if l := readyLabels(n); !maps.Equal(l, ownLabels(n.obj.Labels)) {
			ch.Labels = append(ch.Labels, NodeLabels{Node: n.obj.Name, Labels: l})
		}
		if !n.cold && slices.ContainsFunc(n.obj.Spec.Taints, isWarming) {
			ch.Untaint = append(ch.Untaint, n.obj.Name)
		}
	}
	if !clk.next.IsZero() {
		ch.Recheck = clk.next.Sub(now)
	}
	return ch
}

func kubeletReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// unbound says why a cache has no revision to place, or "" when it has one. A cache keeps its resolved revision
// through transient resolve errors and loses it when its namespace loses access, so the binding, not the Resolved
// condition, decides: a rate limit never pulls a model off its nodes.
func unbound(c *v1alpha1.ModelCache, rev *v1alpha1.ModelRevision) string {
	switch {
	case c.Status.ResolvedRevision == "":
		return "the cache has no resolved revision"
	case rev == nil:
		return fmt.Sprintf("ModelRevision %s does not exist", c.Status.ResolvedRevision)
	}
	return ""
}

// unfetchable says why nodes cannot fetch rev from src yet, or "" when they can.
func unfetchable(src v1alpha1.FetchSource, rev *v1alpha1.ModelRevision) string {
	switch {
	case src == v1alpha1.SourceMirror && rev.Status.Mirror == nil:
		return fmt.Sprintf("waiting for ModelRevision %s to be mirrored", rev.Name)
	case src == v1alpha1.SourceOrigin && rev.Status.Origin == nil:
		return fmt.Sprintf("waiting for the origin credentials of ModelRevision %s", rev.Name)
	}
	return ""
}

// status returns c's placement status, with its CompileCache and Images conditions when compile and images are set,
// and whether it differs from what c has.
func status(c *v1alpha1.ModelCache, counts v1alpha1.NodeCounts, st metav1.ConditionStatus, reason, msg string, compile, images *metav1.Condition, now time.Time) (CacheStatus, bool) {
	conds := slices.Clone(c.Status.Conditions)
	at := metav1.NewTime(now).Rfc3339Copy()
	meta.SetStatusCondition(&conds, metav1.Condition{
		Type: ConditionReady, Status: st, Reason: reason, Message: msg, ObservedGeneration: c.Generation, LastTransitionTime: at,
	})
	set := func(cond *metav1.Condition) *metav1.Condition {
		if cond == nil {
			return nil
		}
		cond.ObservedGeneration, cond.LastTransitionTime = c.Generation, at
		meta.SetStatusCondition(&conds, *cond)
		kept := *meta.FindStatusCondition(conds, cond.Type)
		return &kept
	}
	compile, images = set(compile), set(images)
	ready := *meta.FindStatusCondition(conds, ConditionReady)
	readyAt := c.Status.ReadyAt
	if readyAt == nil && st == metav1.ConditionTrue {
		readyAt = &ready.LastTransitionTime
	}
	return CacheStatus{Namespace: c.Namespace, Name: c.Name, Nodes: counts, Ready: ready, CompileCache: compile, Images: images, ReadyAt: readyAt},
		!sameCondition(meta.FindStatusCondition(c.Status.Conditions, ConditionReady), &ready) ||
			!sameCondition(meta.FindStatusCondition(c.Status.Conditions, ConditionCompileCache), compile) ||
			!sameCondition(meta.FindStatusCondition(c.Status.Conditions, ConditionImages), images) ||
			c.Status.Nodes != counts || readyAt != c.Status.ReadyAt
}

// sameCondition reports whether a and b say the same. Nil is a missing condition.
func sameCondition(a, b *metav1.Condition) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Status == b.Status && a.Reason == b.Reason && a.Message == b.Message &&
		a.ObservedGeneration == b.ObservedGeneration && a.LastTransitionTime.Equal(&b.LastTransitionTime)
}

// compileNamespaces is, by revision, the sorted namespaces that keep compile caches of it: those with a cache of the
// revision that says compileCache: Capture, and that the revision authorizes, so each is in the entry's
// authorizedNamespaces too. Past v1alpha1.MaxCompileNamespaces, the namespaces some NodeCache lists already keep
// their place, so a new opt-in never takes the trees of a namespace that has them. The rest follow by the creation of
// their oldest such cache, then by name. A second run over what the first wrote chooses the same namespaces.
func compileNamespaces(caches []*v1alpha1.ModelCache, revs map[string]*v1alpha1.ModelRevision, nodeCaches []v1alpha1.NodeCache) map[string][]string {
	type candidate struct {
		ns     string
		since  time.Time
		listed bool
	}
	byRev := map[string]map[string]*candidate{}
	for _, c := range caches {
		rev := revs[c.Status.ResolvedRevision]
		if c.Spec.CompileCache != v1alpha1.CompileCacheCapture || !slices.Contains(rev.Status.AuthorizedNamespaces, c.Namespace) {
			continue
		}
		if byRev[rev.Name] == nil {
			byRev[rev.Name] = map[string]*candidate{}
		}
		if n := byRev[rev.Name][c.Namespace]; n == nil || c.CreationTimestamp.Before(&metav1.Time{Time: n.since}) {
			byRev[rev.Name][c.Namespace] = &candidate{ns: c.Namespace, since: c.CreationTimestamp.Time}
		}
	}
	for _, nc := range nodeCaches {
		for _, r := range nc.Spec.Revisions {
			for _, ns := range r.CompileNamespaces {
				if n := byRev[r.Name][ns]; n != nil {
					n.listed = true
				}
			}
		}
	}
	out := make(map[string][]string, len(byRev))
	for rev, candidates := range byRev {
		ranked := slices.SortedFunc(maps.Values(candidates), func(a, b *candidate) int {
			return cmp.Or(cmp.Compare(btoi(!a.listed), btoi(!b.listed)), a.since.Compare(b.since), cmp.Compare(a.ns, b.ns))
		})
		names := make([]string, 0, v1alpha1.MaxCompileNamespaces)
		for _, n := range ranked[:min(len(ranked), v1alpha1.MaxCompileNamespaces)] {
			names = append(names, n.ns)
		}
		out[rev] = slices.Sorted(slices.Values(names))
	}
	return out
}

// compileCondition is c's CompileCache condition, given kept, the namespaces that keep compile caches of its revision.
// It is nil when c does not ask for them, or when rev does not authorize c's namespace, which the Resolved condition
// says.
func compileCondition(c *v1alpha1.ModelCache, rev *v1alpha1.ModelRevision, kept []string) *metav1.Condition {
	if c.Spec.CompileCache != v1alpha1.CompileCacheCapture || !slices.Contains(rev.Status.AuthorizedNamespaces, c.Namespace) {
		return nil
	}
	if slices.Contains(kept, c.Namespace) {
		return &metav1.Condition{Type: ConditionCompileCache, Status: metav1.ConditionTrue, Reason: ReasonEnabled,
			Message: fmt.Sprintf("this namespace keeps compile caches of ModelRevision %s on the nodes that hold it", rev.Name)}
	}
	return &metav1.Condition{Type: ConditionCompileCache, Status: metav1.ConditionFalse, Reason: ReasonTooManyNamespaces,
		Message: fmt.Sprintf("%d other namespaces already keep compile caches of ModelRevision %s, the most one revision allows; this namespace's pods start without one until one of them opts out",
			v1alpha1.MaxCompileNamespaces, rev.Name)}
}

// listImages sets each node's images: those of the caches that target it, the earliest cache first, each image once,
// up to v1alpha1.MaxNodeImages. An image keeps the time placement first listed it on the node. A row without one, as
// an API server whose CRD lacks placedAt stores it, gets the time now.
func listImages(caches []*v1alpha1.ModelCache, targets map[*v1alpha1.ModelCache][]*nodeState, now time.Time) {
	byAge := slices.Clone(caches)
	slices.SortStableFunc(byAge, func(a, b *v1alpha1.ModelCache) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	at := metav1.NewTime(now).Rfc3339Copy()
	for _, c := range byAge {
		for _, n := range targets[c] {
			for _, ref := range c.Spec.Images {
				if len(n.images) == v1alpha1.MaxNodeImages || slices.ContainsFunc(n.images, func(im v1alpha1.NodeImage) bool { return im.Ref == ref }) {
					continue
				}
				placed := at
				if t := n.imagePlaced[ref]; !t.IsZero() {
					placed = metav1.NewTime(t)
				}
				n.images = append(n.images, v1alpha1.NodeImage{Ref: ref, PlacedAt: placed})
			}
		}
	}
}

// imagesCondition is c's Images condition, given the nodes it targets and their images. It is nil when c lists no
// image.
func imagesCondition(c *v1alpha1.ModelCache, imageWarm bool, targets []*nodeState) *metav1.Condition {
	if len(c.Spec.Images) == 0 {
		return nil
	}
	if !imageWarm {
		return &metav1.Condition{Type: ConditionImages, Status: metav1.ConditionFalse, Reason: ReasonDisabled,
			Message: "the operator has not turned image warming on (the chart's imageWarm.enabled), so a node pulls the cache's images only when a pod needs them"}
	}
	short := 0
	for _, n := range targets {
		for _, ref := range c.Spec.Images {
			if !slices.ContainsFunc(n.images, func(im v1alpha1.NodeImage) bool { return im.Ref == ref }) {
				short++
				break
			}
		}
	}
	if short > 0 {
		return &metav1.Condition{Type: ConditionImages, Status: metav1.ConditionFalse, Reason: ReasonTooManyImages,
			Message: fmt.Sprintf("%d of the %d nodes the cache targets list %d images, the most a node lists, without all of this cache's: the images of caches created before it come first, and those nodes pull the rest only when a pod needs them",
				short, len(targets), v1alpha1.MaxNodeImages)}
	}
	return &metav1.Condition{Type: ConditionImages, Status: metav1.ConditionTrue, Reason: ReasonEnabled,
		Message: fmt.Sprintf("the %d nodes the cache targets pull its images while they fetch the model", len(targets))}
}

func sameImage(a, b v1alpha1.NodeImage) bool { return a.Ref == b.Ref && a.PlacedAt.Equal(&b.PlacedAt) }

// wantedRevisions is n's planned NodeCache spec, in name order. Each revision carries the namespaces its
// ModelRevision authorizes, and of those the ones that keep compile caches of it, which the CSI driver checks at mount
// time, whether the agent warms it on mount, and where the agent fetches it from, with the token Secret it sends to
// the origin.
func wantedRevisions(src v1alpha1.FetchSource, n *nodeState, revs map[string]*v1alpha1.ModelRevision, compile map[string][]string) []v1alpha1.NodeRevision {
	out := make([]v1alpha1.NodeRevision, 0, len(n.want))
	for _, name := range slices.Sorted(maps.Keys(n.want)) {
		rev := revs[name]
		if rev == nil {
			// Its ModelRevision is missing, as until the resolver recreates it, so the node keeps its entry as it is.
			have := normalized(n.nc.Spec.Revisions)
			out = append(out, have[slices.IndexFunc(have, func(r v1alpha1.NodeRevision) bool { return r.Name == name })])
			continue
		}
		r := v1alpha1.NodeRevision{Name: name, Warm: v1alpha1.WarmNone, Source: src}
		if n.warm[name] {
			r.Warm = v1alpha1.WarmOnMount
		}
		if len(rev.Status.AuthorizedNamespaces) > 0 {
			r.AuthorizedNamespaces = slices.Sorted(slices.Values(rev.Status.AuthorizedNamespaces))
		}
		r.CompileNamespaces = slices.Clone(compile[name])
		// A revision a node keeps before its origin access is in place, as right after the mirror is turned off, is
		// listed without its Secret: a gated one fails once on the node, and is retried with the Secret.
		if src == v1alpha1.SourceOrigin && rev.Status.Origin != nil {
			r.CredentialsSecret = rev.Status.Origin.CredentialsSecret
		}
		out = append(out, r)
	}
	return out
}

func normalized(rs []v1alpha1.NodeRevision) []v1alpha1.NodeRevision {
	out := make([]v1alpha1.NodeRevision, len(rs))
	for i, r := range rs {
		out[i] = v1alpha1.NodeRevision{Name: r.Name, Warm: r.Warm, Source: r.Source, CredentialsSecret: r.CredentialsSecret}
		if len(r.AuthorizedNamespaces) > 0 {
			out[i].AuthorizedNamespaces = slices.Sorted(slices.Values(r.AuthorizedNamespaces))
		}
		if len(r.CompileNamespaces) > 0 {
			out[i].CompileNamespaces = slices.Sorted(slices.Values(r.CompileNamespaces))
		}
	}
	slices.SortFunc(out, func(a, b v1alpha1.NodeRevision) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func sameRevision(a, b v1alpha1.NodeRevision) bool {
	return a.Name == b.Name && a.Warm == b.Warm && a.Source == b.Source && a.CredentialsSecret == b.CredentialsSecret &&
		slices.Equal(a.AuthorizedNamespaces, b.AuthorizedNamespaces) && slices.Equal(a.CompileNamespaces, b.CompileNamespaces)
}

// readyLabels labels the revisions Ready on n that it still holds. Past the cap, the ones that became Ready first
// keep their labels, so a new revision never displaces a label pods may already rely on.
func readyLabels(n *nodeState) map[string]string {
	var ready []v1alpha1.NodeRevisionStatus
	for name := range n.want {
		if s := n.stat[name]; s.Phase == v1alpha1.PhaseReady {
			ready = append(ready, s)
		}
	}
	slices.SortFunc(ready, func(a, b v1alpha1.NodeRevisionStatus) int {
		return cmp.Or(compareTime(a.VerifiedAt, b.VerifiedAt), cmp.Compare(a.Name, b.Name))
	})
	out := map[string]string{}
	for _, s := range ready[:min(len(ready), LabelCap)] {
		out[LabelPrefix+s.Name] = LabelValue
	}
	return out
}

// compareTime orders times oldest first, with a missing time last.
func compareTime(a, b *metav1.Time) int {
	switch {
	case a == nil || b == nil:
		return cmp.Compare(btoi(a == nil), btoi(b == nil))
	case a.Before(b):
		return -1
	case b.Before(a):
		return 1
	}
	return 0
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ownLabels is the subset of a node's labels placement writes.
func ownLabels(l map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range l {
		if strings.HasPrefix(k, LabelPrefix) {
			out[k] = v
		}
	}
	return out
}

func isWarming(t corev1.Taint) bool { return t.Key == WarmingTaint }
