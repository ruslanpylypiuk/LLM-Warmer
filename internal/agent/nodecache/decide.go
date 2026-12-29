// Package nodecache is the node agent's reconciler. It makes the node store hold exactly the revisions in its
// node's NodeCache spec, fetching each from where the spec says, the regional mirror or the revision's origin, answers
// the spec's compile cache capture requests, keeps the compile cache trees its entries and requests name, pulls the
// spec's images, and is the only writer of that NodeCache's status.
package nodecache

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/compile"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/warm"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

const (
	// progressInterval is the shortest gap between status writes while any fetch runs, and how often progress is
	// reported.
	progressInterval = 5 * time.Second
	// idleInterval is how often free space and residentBytes are refreshed when nothing else happens.
	idleInterval = 30 * time.Second
	// driftInterval is the longest a small change of only those two goes unwritten. Unrelated writes to the disk and
	// the page cache change them all the time, and at 1000 nodes a write each per idleInterval is 33 a second.
	driftInterval = 10 * time.Minute
	// A small change is under driftPercent of the disk or the revision, and under driftBytes.
	driftPercent = 1
	driftBytes   = 1 << 30
	retryBase    = 10 * time.Second
	retryMax     = 5 * time.Minute

	msgNoRevision = "waiting for its ModelRevision"
	msgNoMirror   = "waiting for mirror"
	msgKept       = "not in spec; kept until no pod mounts it"
	msgDiskProbe  = "waiting for the disk throughput probe"
	msgNoGPU      = "cannot read the node's GPUs, which a tree's name holds"
	msgNoRoom     = "waiting for disk space: needs %d bytes, and %d are free above the disk floor of %d"
)

// observed is everything decide reads.
type observed struct {
	spec []v1alpha1.NodeRevision
	prev v1alpha1.NodeCacheStatus
	// revisions are the ModelRevisions the spec names that exist, by name.
	revisions map[string]*v1alpha1.ModelRevision
	disk      []store.Revision
	fetches   map[manifest.RevisionName]fetchState
	// resident is the page-cache bytes of each complete revision on disk.
	resident map[manifest.RevisionName]int64
	// inUse is how many pods mount each revision.
	inUse          map[manifest.RevisionName]int32
	capacity, free int64
	// floor is the free space below which the store starts no file.
	floor int64
	// unallocated is the disk space each revision in revisions has still to take, by name. A blob that two of them
	// share counts for each until it starts.
	unallocated map[string]int64
	// reserved is the space partial downloads hold beyond their fetched chunks.
	reserved int64
	// io is what was measured so far, nil if nothing was.
	io           *v1alpha1.NodeIO
	mirrorProbed bool
	// diskProbing holds back new fetches, so the disk probe reads an idle disk.
	diskProbing bool
	// gpu is the node's GPUs as read this pass, nil on a node without an NVIDIA driver or whose files did not read.
	gpu *v1alpha1.NodeGPU
	// gpuFailed says the GPU read failed this pass, so the node's class is not known.
	gpuFailed bool
	// captures and entries are the spec's compile cache requests and entries.
	captures []v1alpha1.NodeCapture
	entries  []v1alpha1.NodeCompileCache
	// trees are the compile cache trees on disk.
	trees []compile.Tree
	// answers are the answers to requests captured this pass.
	answers map[types.UID]v1alpha1.NodeCaptureStatus
	// images are the spec's images, and pulls the pull readers on the node. Without pulling the agent has no puller,
	// and every image is Failed.
	images       []v1alpha1.NodeImage
	pulls        []warm.Pull
	pulling      bool
	pullDeadline time.Duration
	// pullFailures are each image's last failed pull, as the last written status has them.
	pullFailures map[v1alpha1.ImageRef]pullFailure
	// started are the pull readers created this pass, with each create's error.
	started   map[v1alpha1.ImageRef]error
	lastWrite time.Time
	now       time.Time
}

// fetchState is a snapshot of one revision's latest fetch.
type fetchState struct {
	running bool
	// fromMirror is set when the fetch reads the regional mirror, and clear when it reads the origin.
	fromMirror bool
	// done is the bytes of the revision on disk, as the fetch last reported them.
	done           int64
	started, ended time.Time
	// err is why the attempt failed. It is nil while running, after a success, and after a cancel.
	err error
	// failures counts consecutive failed attempts.
	failures int
}

// job is a revision to fetch, from the regional mirror when mirror is set and from its origin otherwise.
type job struct {
	name     manifest.RevisionName
	manifest manifest.Manifest
	mirror   *s3.Location
	origin   origin
}

// origin is a revision's Hugging Face commit, read with the token in the credentials Secret, or with none when it is
// empty.
type origin struct{ repo, commit, credentials string }

// from names where j reads, for logs.
func (j job) from() string {
	if j.mirror != nil {
		return j.mirror.URI()
	}
	return "hf://" + j.origin.repo + "@" + j.origin.commit
}

// mirrorBlob is the blob the mirror throughput probe reads.
type mirrorBlob struct {
	file   manifest.File
	mirror s3.Location
}

// plan is the work for one reconcile, done in field order.
type plan struct {
	// probe, if set, is read to measure mirror throughput before any fetch starts.
	probe  *mirrorBlob
	cancel []manifest.RevisionName
	remove []manifest.RevisionName
	// keep holds every blob of the spec revisions whose manifest is known. Partial downloads of other blobs are
	// dropped. Nil skips that, while a cancelled fetch may still hold one.
	keep  map[manifest.Digest]bool
	start []job
	// capture are the requests to answer before the status is written: decide runs again with their answers.
	capture []v1alpha1.NodeCapture
	// keepTrees are the trees an entry or a request names. Every other tree is deleted.
	keepTrees map[string]bool
	// startPulls are the images to create a pull reader for before the status is written: decide runs again with the
	// results.
	startPulls []v1alpha1.ImageRef
	// pulled are the images whose pull ended this pass, to report, and stopPulls the pull readers to delete. Both wait
	// for the status to record them, and pullFailures replaces the reconciler's then.
	pulled       []pullEnd
	stopPulls    []warm.Pull
	pullFailures map[v1alpha1.ImageRef]pullFailure
	status       v1alpha1.NodeCacheStatus
	writeStatus  bool
	requeueAfter time.Duration
}

func decide(o observed) plan {
	var p plan
	disk := map[manifest.RevisionName]store.Revision{}
	for _, d := range o.disk {
		disk[d.Name] = d
	}
	prev := map[string]v1alpha1.NodeRevisionStatus{}
	for _, s := range o.prev.Revisions {
		prev[s.Name] = s
	}
	wanted := map[manifest.RevisionName]bool{}
	keep := map[manifest.Digest]bool{}
	running := false
	for _, f := range o.fetches {
		running = running || f.running
	}
	// room is the free space above the floor that running fetches will not take. A revision starts only if the space
	// it has still to take fits, so the store, which keeps the floor at each file it starts, refuses one only when
	// something else takes the space meanwhile.
	room := o.free - o.floor
	for name, f := range o.fetches {
		if f.running {
			room -= o.unallocated[name.String()]
		}
	}
	requeue := idleInterval
	statuses := make([]v1alpha1.NodeRevisionStatus, 0, len(o.spec))
	add := func(st v1alpha1.NodeRevisionStatus) { statuses = append(statuses, st) }

	for _, want := range o.spec {
		st := v1alpha1.NodeRevisionStatus{Name: want.Name, FetchSeconds: prev[want.Name].FetchSeconds}
		name, err := manifest.ParseRevisionName(want.Name)
		if err != nil {
			st.Phase, st.Message = v1alpha1.PhaseFailed, err.Error()
			add(st)
			continue
		}
		wanted[name] = true
		rev := o.revisions[want.Name]
		if rev == nil {
			st.Phase, st.Message = v1alpha1.PhasePending, msgNoRevision
			add(st)
			continue
		}
		m, err := rev.Spec.Manifest()
		if err != nil {
			st.Phase, st.Message = v1alpha1.PhaseFailed, "invalid ModelRevision: "+err.Error()
			add(st)
			continue
		}
		for _, f := range m.Files() {
			keep[f.Digest] = true
		}
		// The spec, not the revision, says where to fetch: a revision placed for the mirror is never read from the
		// origin, even when this agent's copy of the ModelRevision has not seen the mirror yet.
		fromMirror := want.Source == v1alpha1.SourceMirror
		var mirror *s3.Location
		var mirrorErr error
		if fromMirror && rev.Status.Mirror != nil {
			loc, err := s3.ParseURI(rev.Status.Mirror.URI)
			mirror, mirrorErr = &loc, err
		}
		if mirrorErr == nil && mirror != nil && !o.mirrorProbed && m.Len() > 0 {
			b := slices.MaxFunc(m.Files(), func(a, b manifest.File) int { return cmp.Compare(a.Size, b.Size) })
			if p.probe == nil || b.Size > p.probe.file.Size {
				p.probe = &mirrorBlob{file: b, mirror: *mirror}
			}
		}

		f, fetched := o.fetches[name]
		// A fetch whose entry now names the other source, as when the mirror is turned on or off, is cancelled. The
		// chunks it wrote stay, and the next fetch reads the rest from the new source.
		if f.running && f.fromMirror != fromMirror {
			p.cancel = append(p.cancel, name)
		}
		d := disk[name]
		st.Bytes, st.InUse = d.Bytes, o.inUse[name]
		switch retryAt := f.ended.Add(retryDelay(f)); {
		case f.running:
			st.Phase, st.Bytes = v1alpha1.PhaseFetching, max(d.Bytes, f.done)
		case d.Complete() && d.Manifest == m.Digest():
			st.Phase = v1alpha1.PhaseReady
			st.ResidentBytes = o.resident[name]
			verified := metav1.NewTime(d.VerifiedAt).Rfc3339Copy()
			st.VerifiedAt = &verified
			if fetched && f.err == nil && !f.ended.IsZero() {
				st.FetchSeconds = int32(math.Round(f.ended.Sub(f.started).Seconds()))
			}
		case f.err != nil && o.now.Before(retryAt):
			st.Phase, st.Message, st.Bytes = v1alpha1.PhaseFailed, f.err.Error(), max(d.Bytes, f.done)
			requeue = min(requeue, retryAt.Sub(o.now))
		case mirrorErr != nil:
			st.Phase, st.Message = v1alpha1.PhaseFailed, "invalid mirror: "+mirrorErr.Error()
		case fromMirror && mirror == nil:
			st.Phase, st.Message = v1alpha1.PhasePending, msgNoMirror
		case o.diskProbing:
			st.Phase, st.Message = v1alpha1.PhasePending, msgDiskProbe
		// One whose files have all started takes no more space, so it starts even below the floor.
		case o.unallocated[want.Name] > max(room, 0):
			st.Phase, st.Bytes = v1alpha1.PhaseFailed, max(d.Bytes, f.done)
			st.Message = fmt.Sprintf(msgNoRoom, o.unallocated[want.Name], max(room, 0), o.floor)
		default:
			room -= o.unallocated[want.Name]
			st.Phase = v1alpha1.PhaseFetching
			j := job{name: name, manifest: m, mirror: mirror}
			if !fromMirror {
				hf := rev.Spec.Source.HuggingFace
				j.origin = origin{repo: hf.Repo, commit: hf.Commit, credentials: want.CredentialsSecret}
			}
			p.start = append(p.start, j)
			running = true
		}
		add(st)
	}

	stopping := false
	for name, f := range o.fetches {
		if !wanted[name] {
			p.cancel = append(p.cancel, name)
			stopping = stopping || f.running
		}
	}
	for _, d := range o.disk {
		// A cancelled fetch holds its revision's lock until it returns, and its end starts the next pass.
		if wanted[d.Name] || o.fetches[d.Name].running {
			continue
		}
		if n := o.inUse[d.Name]; n > 0 {
			st := v1alpha1.NodeRevisionStatus{Name: d.Name.String(), Phase: v1alpha1.PhasePending, Bytes: d.Bytes, InUse: n, Message: msgKept}
			if d.Complete() {
				verified := metav1.NewTime(d.VerifiedAt).Rfc3339Copy()
				st.Phase, st.VerifiedAt, st.ResidentBytes = v1alpha1.PhaseReady, &verified, o.resident[d.Name]
			}
			add(st)
			continue
		}
		p.remove = append(p.remove, d.Name)
	}
	if !stopping {
		p.keep = keep
	}
	answers, answered := decideCaptures(o, &p)
	images, next := decideImages(o, &p)
	requeue = min(requeue, next)

	p.status = v1alpha1.NodeCacheStatus{
		CapacityBytes: o.capacity,
		FreeBytes:     o.free,
		ReservedBytes: o.reserved,
		IO:            o.io.DeepCopy(),
		Revisions:     statuses,
		GPU:           o.gpu,
		CompileCaches: decideTrees(o, &p),
		Captures:      answers,
		Images:        images,
		Conditions:    o.prev.Conditions,
	}
	if running {
		requeue = min(requeue, progressInterval)
	}
	if !equality.Semantic.DeepEqual(o.prev, p.status) && (o.now.Sub(o.lastWrite) >= driftInterval || !onlyDrifted(o.prev, p.status)) {
		// A new answer goes out at once, as a pod waits at its readiness gate for it, and so does a pull's phase,
		// which placement's warming taint waits for.
		pulled := !equality.Semantic.DeepEqual(o.prev.Images, images)
		if wait := o.lastWrite.Add(progressInterval).Sub(o.now); running && wait > 0 && !answered && !pulled {
			requeue = min(requeue, wait)
		} else {
			p.writeStatus = true
		}
	}
	p.requeueAfter = requeue
	return p
}

// onlyDrifted says next differs from prev, the last written status, in nothing but a small change of free space or of
// resident bytes. Slow drift adds up against prev, so it is written once it is no longer small.
func onlyDrifted(prev, next v1alpha1.NodeCacheStatus) bool {
	small := func(a, b, of int64) bool { return max(a-b, b-a) < min(of/100*driftPercent, driftBytes) }
	if small(prev.FreeBytes, next.FreeBytes, next.CapacityBytes) {
		next.FreeBytes = prev.FreeBytes
	}
	if len(prev.Revisions) == len(next.Revisions) {
		next.Revisions = slices.Clone(next.Revisions)
		for i, was := range prev.Revisions {
			if st := &next.Revisions[i]; small(was.ResidentBytes, st.ResidentBytes, st.Bytes) {
				st.ResidentBytes = was.ResidentBytes
			}
		}
	}
	return equality.Semantic.DeepEqual(prev, next)
}

// decideCaptures returns the answer to each request in the spec, and whether one is new. An answer never changes, so
// one in the status is kept while its request is in the spec. A request without one is answered by a capture, which
// p.capture asks for, or at once when the node's class is not known.
func decideCaptures(o observed, p *plan) ([]v1alpha1.NodeCaptureStatus, bool) {
	prev := map[types.UID]v1alpha1.NodeCaptureStatus{}
	for _, a := range o.prev.Captures {
		prev[a.PodUID] = a
	}
	p.keepTrees = map[string]bool{}
	var answers []v1alpha1.NodeCaptureStatus
	answered := false
	for _, c := range o.captures {
		a, ok := prev[c.PodUID]
		if !ok {
			switch fresh, ok := o.answers[c.PodUID]; {
			case ok:
				a = fresh
			case o.gpuFailed:
				a = v1alpha1.NodeCaptureStatus{PodUID: c.PodUID, Phase: v1alpha1.CaptureFailed, Message: msgNoGPU}
			default:
				p.capture = append(p.capture, c)
				continue
			}
			answered = true
		}
		answers = append(answers, a)
		if a.Name != "" {
			p.keepTrees[a.Name] = true
		}
	}
	return answers, answered
}

// decideTrees returns the status of each entry. A tree is Ready when it is on disk with its marker and the entry's name
// is the one this node computes for it. A GPU read that failed keeps the entry's last status, as it says nothing
// about the tree.
func decideTrees(o observed, p *plan) []v1alpha1.NodeCompileCacheStatus {
	onDisk := map[string]compile.Tree{}
	for _, t := range o.trees {
		onDisk[t.Name] = t
	}
	prev := map[string]v1alpha1.NodeCompileCacheStatus{}
	for _, st := range o.prev.CompileCaches {
		prev[st.Name] = st
	}
	node := compilekey.NodeClassOf(o.gpu)
	var out []v1alpha1.NodeCompileCacheStatus
	for _, e := range o.entries {
		p.keepTrees[e.Name] = true
		st := v1alpha1.NodeCompileCacheStatus{Name: e.Name, Phase: v1alpha1.TreeMissing}
		t, ok := onDisk[e.Name]
		switch last, known := prev[e.Name]; {
		case o.gpuFailed && known:
			st = last
		case !o.gpuFailed && ok && !t.Manifest.IsZero() && t.Manifest.String() == e.ManifestDigest && treeName(e, node) == e.Name:
			st.Phase, st.Bytes = v1alpha1.TreeReady, t.Bytes
		}
		out = append(out, st)
	}
	return out
}

// treeName is the name this node computes for the entry e, or "" when e's key or digest does not parse.
func treeName(e v1alpha1.NodeCompileCache, node compilekey.NodeClass) string {
	key, err := compilekey.ParseKey(e.PodKey)
	if err != nil {
		return ""
	}
	digest, err := manifest.ParseDigest(e.ManifestDigest)
	if err != nil {
		return ""
	}
	return compilekey.Tree{Namespace: e.Namespace, ServiceAccount: e.ServiceAccount, Revision: e.Revision, Key: key, Node: node, Manifest: digest}.Name()
}

// retryDelay is how long a revision waits after a failed fetch: as long as the origin asked, as Hugging Face does
// with a 429, or else the backoff for its nth consecutive failure.
func retryDelay(f fetchState) time.Duration {
	var retry *source.RetryableError
	if errors.As(f.err, &retry) && retry.After > 0 {
		return retry.After
	}
	return backoff(f.failures)
}

// backoff is how long a revision waits after its nth consecutive failure.
func backoff(failures int) time.Duration {
	d := retryBase
	for i := 1; i < failures && d < retryMax; i++ {
		d *= 2
	}
	return min(d, retryMax)
}
