// Package nodecache is the node agent's reconciler. It makes the node store hold exactly the revisions in its
// node's NodeCache spec, fetching each from where the spec says, the regional mirror or the revision's origin, and is
// the only writer of that NodeCache's status.
package nodecache

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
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
	retryBase    = 10 * time.Second
	retryMax     = 5 * time.Minute

	msgNoRevision = "waiting for its ModelRevision"
	msgNoMirror   = "waiting for mirror"
	msgKept       = "not in spec; kept until no pod mounts it"
	msgDiskProbe  = "waiting for the disk throughput probe"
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
	// reserved is the space partial downloads hold beyond their fetched chunks.
	reserved int64
	// io is what was measured so far, nil if nothing was.
	io           *v1alpha1.NodeIO
	mirrorProbed bool
	// diskProbing holds back new fetches, so the disk probe reads an idle disk.
	diskProbing bool
	// gpu is the node's GPUs as read this pass, nil on a node without an NVIDIA driver or whose files did not read.
	gpu       *v1alpha1.NodeGPU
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
	keep         map[manifest.Digest]bool
	start        []job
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
		default:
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

	p.status = v1alpha1.NodeCacheStatus{
		CapacityBytes: o.capacity,
		FreeBytes:     o.free,
		ReservedBytes: o.reserved,
		IO:            o.io.DeepCopy(),
		Revisions:     statuses,
		GPU:           o.gpu,
		Conditions:    o.prev.Conditions,
	}
	if running {
		requeue = min(requeue, progressInterval)
	}
	if !equality.Semantic.DeepEqual(o.prev, p.status) {
		if wait := o.lastWrite.Add(progressInterval).Sub(o.now); running && wait > 0 {
			requeue = min(requeue, wait)
		} else {
			p.writeStatus = true
		}
	}
	p.requeueAfter = requeue
	return p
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
