package nodecache

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/placement"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/store"
)

var t0 = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

const testMirror = "s3://mirror/modelwarm"

// testRevision returns a ModelRevision holding files of the given sizes, mirrored when mirrored is set.
func testRevision(t *testing.T, name string, mirrored bool, sizes ...int) (*v1alpha1.ModelRevision, manifest.Manifest) {
	t.Helper()
	contents := map[string][]byte{}
	for i, n := range sizes {
		b := make([]byte, n)
		for j := range b {
			b[j] = byte(i + j*7)
		}
		contents[name+"-"+string(rune('a'+i))+".bin"] = b
	}
	return revisionOf(t, name, mirrored, contents)
}

func revisionOf(t *testing.T, name string, mirrored bool, contents map[string][]byte) (*v1alpha1.ModelRevision, manifest.Manifest) {
	t.Helper()
	var files []manifest.File
	for p, b := range contents {
		h := manifest.SHA256.NewHasher(int64(len(b)))
		h.Write(b)
		f, err := manifest.NewFile(p, int64(len(b)), h.Digest())
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	m, err := manifest.New(files)
	if err != nil {
		t.Fatal(err)
	}
	rev := &v1alpha1.ModelRevision{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.ModelRevisionSpec{
		Source:         v1alpha1.RevisionSource{HuggingFace: &v1alpha1.HuggingFaceCommit{Repo: "acme/model", Commit: "0e9e39f249a16976918f6564b8830bc894c89659"}},
		ManifestDigest: m.Digest().String(),
	}}
	for _, f := range m.Files() {
		rev.Spec.Files = append(rev.Spec.Files, v1alpha1.RevisionFile{Path: f.Path, Size: f.Size, Digest: f.Digest.String()})
	}
	if mirrored {
		rev.Status.Mirror = &v1alpha1.Mirror{URI: testMirror}
	}
	return rev, m
}

func revName(t *testing.T, s string) manifest.RevisionName {
	t.Helper()
	n, err := manifest.ParseRevisionName(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func phases(st v1alpha1.NodeCacheStatus) []string {
	var out []string
	for _, r := range st.Revisions {
		out = append(out, r.Name+"="+string(r.Phase))
	}
	return out
}

func names(ns []manifest.RevisionName) []string {
	var out []string
	for _, n := range ns {
		out = append(out, n.String())
	}
	slices.Sort(out)
	return out
}

func TestDecide(t *testing.T) {
	ready, mReady := testRevision(t, "ready", true, 100, 300)
	fresh, mFresh := testRevision(t, "fresh", true, 50, 900)
	unmirrored, _ := testRevision(t, "unmirrored", false, 10)
	bad, _ := testRevision(t, "bad", true, 10)
	bad.Spec.ManifestDigest = "sha256:" + "00000000000000000000000000000000000000000000000000000000000000ff"
	spec := func(ns ...string) []v1alpha1.NodeRevision {
		var out []v1alpha1.NodeRevision
		for _, n := range ns {
			out = append(out, v1alpha1.NodeRevision{Name: n, Source: v1alpha1.SourceMirror})
		}
		return out
	}
	revs := map[string]*v1alpha1.ModelRevision{"ready": ready, "fresh": fresh, "unmirrored": unmirrored, "bad": bad}
	verified := t0.Add(-time.Hour)
	readyOnDisk := store.Revision{Name: revName(t, "ready"), Manifest: mReady.Digest(), Bytes: 400, VerifiedAt: verified}
	boom := errors.New("s3: get: 503 SlowDown")

	type want struct {
		phases                []string
		start, cancel, remove []string
		keepNil               bool
		write                 bool
		requeue               time.Duration
		probe                 string
	}
	for _, tc := range []struct {
		name string
		o    observed
		want want
		// check, if set, makes extra assertions on the plan.
		check func(t *testing.T, p plan)
	}{
		{
			name: "pending without ModelRevision",
			o:    observed{spec: spec("ghost"), mirrorProbed: true},
			want: want{phases: []string{"ghost=Pending"}, write: true, requeue: idleInterval},
			check: func(t *testing.T, p plan) {
				if msg := p.status.Revisions[0].Message; msg != msgNoRevision {
					t.Errorf("message %q, want %q", msg, msgNoRevision)
				}
			},
		},
		{
			// Placement puts a revision in the spec for the mirror only once it is mirrored, so this agent's copy of the
			// ModelRevision is behind. It waits: it never reads the origin for a revision placed for the mirror.
			name: "a mirror entry of a revision not seen mirrored waits, and never reads the origin",
			o:    observed{spec: spec("unmirrored"), revisions: revs},
			want: want{phases: []string{"unmirrored=Pending"}, write: true, requeue: idleInterval},
			check: func(t *testing.T, p plan) {
				if msg := p.status.Revisions[0].Message; msg != msgNoMirror {
					t.Errorf("message %q, want %q", msg, msgNoMirror)
				}
			},
		},
		{
			name: "invalid manifest fails without fetching",
			o:    observed{spec: spec("bad"), revisions: revs, mirrorProbed: true},
			want: want{phases: []string{"bad=Failed"}, write: true, requeue: idleInterval},
		},
		{
			name: "missing revision is fetched, after probing the mirror with the largest blob",
			o:    observed{spec: spec("fresh", "ready"), revisions: revs, disk: []store.Revision{readyOnDisk}},
			want: want{phases: []string{"fresh=Fetching", "ready=Ready"}, start: []string{"fresh"}, write: true,
				requeue: progressInterval, probe: "fresh-b.bin"},
		},
		{
			name: "ready revision reports disk bytes, marker time, residency and fetch time",
			o: observed{spec: spec("ready"), revisions: revs, disk: []store.Revision{readyOnDisk}, mirrorProbed: true,
				resident: map[manifest.RevisionName]int64{revName(t, "ready"): 123},
				fetches:  map[manifest.RevisionName]fetchState{revName(t, "ready"): {started: t0.Add(-90 * time.Second), ended: t0.Add(-5 * time.Second)}}},
			want: want{phases: []string{"ready=Ready"}, write: true, requeue: idleInterval},
			check: func(t *testing.T, p plan) {
				got := p.status.Revisions[0]
				if got.Bytes != 400 || got.ResidentBytes != 123 || got.FetchSeconds != 85 || !got.VerifiedAt.Time.Equal(verified) {
					t.Errorf("status %+v, want bytes 400, resident 123, fetchSeconds 85, verifiedAt %v", got, verified)
				}
			},
		},
		{
			name: "revision dropped from spec is removed, and partials of unwanted blobs dropped",
			o:    observed{spec: spec("fresh"), revisions: revs, disk: []store.Revision{readyOnDisk}, mirrorProbed: true},
			want: want{phases: []string{"fresh=Fetching"}, start: []string{"fresh"}, remove: []string{"ready"}, write: true, requeue: progressInterval},
			check: func(t *testing.T, p plan) {
				for _, f := range mFresh.Files() {
					if !p.keep[f.Digest] {
						t.Errorf("keep misses %s of a wanted revision", f.Path)
					}
				}
				for _, f := range mReady.Files() {
					if p.keep[f.Digest] {
						t.Errorf("keep holds %s of a dropped revision", f.Path)
					}
				}
			},
		},
		{
			name: "running fetch of a dropped revision is cancelled before its revision is removed",
			o: observed{spec: spec(), revisions: revs, disk: []store.Revision{{Name: revName(t, "fresh"), Bytes: 50}}, mirrorProbed: true,
				fetches: map[manifest.RevisionName]fetchState{revName(t, "fresh"): {running: true, fromMirror: true, started: t0}}},
			want: want{phases: nil, cancel: []string{"fresh"}, keepNil: true, write: false, requeue: progressInterval},
		},
		{
			name: "failed fetch waits out its backoff",
			o: observed{spec: spec("fresh"), revisions: revs, mirrorProbed: true,
				fetches: map[manifest.RevisionName]fetchState{revName(t, "fresh"): {err: boom, failures: 2, done: 700, started: t0.Add(-time.Minute), ended: t0.Add(-5 * time.Second)}}},
			want: want{phases: []string{"fresh=Failed"}, write: true, requeue: 15 * time.Second},
			check: func(t *testing.T, p plan) {
				if got := p.status.Revisions[0]; got.Message != boom.Error() || got.Bytes != 700 {
					t.Errorf("status %+v, want message %q and bytes 700", got, boom)
				}
			},
		},
		{
			name: "failed fetch is retried after its backoff",
			o: observed{spec: spec("fresh"), revisions: revs, mirrorProbed: true,
				fetches: map[manifest.RevisionName]fetchState{revName(t, "fresh"): {err: boom, failures: 2, started: t0.Add(-time.Minute), ended: t0.Add(-21 * time.Second)}}},
			want: want{phases: []string{"fresh=Fetching"}, start: []string{"fresh"}, write: true, requeue: progressInterval},
		},
		{
			name: "cancelled fetch of a wanted revision restarts at once",
			o: observed{spec: spec("fresh"), revisions: revs, mirrorProbed: true,
				fetches: map[manifest.RevisionName]fetchState{revName(t, "fresh"): {failures: 1, started: t0.Add(-time.Minute), ended: t0.Add(-time.Second)}}},
			want: want{phases: []string{"fresh=Fetching"}, start: []string{"fresh"}, write: true, requeue: progressInterval},
		},
		{
			name: "progress is written at most every 5 s while fetching",
			o: observed{spec: spec("fresh"), revisions: revs, mirrorProbed: true, lastWrite: t0.Add(-2 * time.Second),
				prev:    v1alpha1.NodeCacheStatus{Revisions: []v1alpha1.NodeRevisionStatus{{Name: "fresh", Phase: v1alpha1.PhaseFetching, Bytes: 100}}},
				fetches: map[manifest.RevisionName]fetchState{revName(t, "fresh"): {running: true, fromMirror: true, done: 500, started: t0.Add(-time.Minute)}}},
			want: want{phases: []string{"fresh=Fetching"}, write: false, requeue: 3 * time.Second},
		},
		{
			name: "progress is written once 5 s have passed",
			o: observed{spec: spec("fresh"), revisions: revs, mirrorProbed: true, lastWrite: t0.Add(-6 * time.Second),
				prev:    v1alpha1.NodeCacheStatus{Revisions: []v1alpha1.NodeRevisionStatus{{Name: "fresh", Phase: v1alpha1.PhaseFetching, Bytes: 100}}},
				fetches: map[manifest.RevisionName]fetchState{revName(t, "fresh"): {running: true, fromMirror: true, done: 500, started: t0.Add(-time.Minute)}}},
			want: want{phases: []string{"fresh=Fetching"}, write: true, requeue: progressInterval},
		},
		{
			name: "with no fetch running a change is written at once",
			o: observed{spec: spec("unmirrored"), revisions: revs, mirrorProbed: true, lastWrite: t0.Add(-time.Second),
				prev: v1alpha1.NodeCacheStatus{FreeBytes: 1}},
			want: want{phases: []string{"unmirrored=Pending"}, write: true, requeue: idleInterval},
		},
		{
			name: "an unchanged status is not written",
			o: observed{spec: spec("unmirrored"), revisions: revs, mirrorProbed: true,
				prev: v1alpha1.NodeCacheStatus{Revisions: []v1alpha1.NodeRevisionStatus{{Name: "unmirrored", Phase: v1alpha1.PhasePending, Message: msgNoMirror}}}},
			want: want{phases: []string{"unmirrored=Pending"}, write: false, requeue: idleInterval},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.o.now = t0
			p := decide(tc.o)
			startNames := make([]manifest.RevisionName, len(p.start))
			for i, j := range p.start {
				startNames[i] = j.name
			}
			probe := ""
			if p.probe != nil {
				probe = p.probe.file.Path
			}
			got := want{phases: phases(p.status), start: names(startNames), cancel: names(p.cancel), remove: names(p.remove),
				keepNil: p.keep == nil, write: p.writeStatus, requeue: p.requeueAfter, probe: probe}
			if !slices.Equal(got.phases, tc.want.phases) || !slices.Equal(got.start, tc.want.start) ||
				!slices.Equal(got.cancel, tc.want.cancel) || !slices.Equal(got.remove, tc.want.remove) ||
				got.keepNil != tc.want.keepNil || got.write != tc.want.write || got.requeue != tc.want.requeue || got.probe != tc.want.probe {
				t.Errorf("plan\n got %+v\nwant %+v", got, tc.want)
			}
			if tc.check != nil {
				tc.check(t, p)
			}
		})
	}
}

// Unrelated writes move the free space and the page cache all the time. A small move alone is not worth a write to the
// API server from every node, but it is written in the end, and it never holds back any other change.
func TestDecideSmallDrift(t *testing.T) {
	const gib = 1 << 30
	rev, m := testRevision(t, "ready", true, 100_000)
	name := revName(t, "ready")
	base := observed{spec: []v1alpha1.NodeRevision{{Name: "ready", Source: v1alpha1.SourceMirror}},
		revisions: map[string]*v1alpha1.ModelRevision{"ready": rev}, mirrorProbed: true,
		disk:     []store.Revision{{Name: name, Manifest: m.Digest(), Bytes: m.Size(), VerifiedAt: t0.Add(-time.Hour)}},
		resident: map[manifest.RevisionName]int64{name: 50_000}, capacity: 1000 * gib, free: 500 * gib, now: t0}
	base.prev = decide(base).status
	if got := phases(base.prev); !slices.Equal(got, []string{"ready=Ready"}) {
		t.Fatalf("phases %v, want ready=Ready", got)
	}
	for _, tc := range []struct {
		name     string
		free     int64
		capacity int64
		resident int64
		inUse    int32
		since    time.Duration
		want     bool
	}{
		{name: "nothing changed", since: time.Hour},
		{name: "free space under 1 GiB down", free: -gib + 1, since: time.Minute},
		{name: "free space under 1 GiB up", free: gib - 1, since: time.Minute},
		{name: "free space 1 GiB down", free: -gib, since: time.Minute, want: true},
		{name: "free space 1% of a small disk", free: -gib / 2, capacity: -950 * gib, since: time.Minute, want: true},
		{name: "resident bytes under 1% of the revision", resident: -999, since: time.Minute},
		{name: "resident bytes 1% of the revision", resident: -1000, since: time.Minute, want: true},
		{name: "a small change after 10 minutes", free: 1, since: driftInterval, want: true},
		{name: "a small change just before 10 minutes", free: 1, resident: 1, since: driftInterval - time.Second},
		{name: "a small change with a new mount", free: 1, inUse: 1, since: time.Second, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := base
			o.free += tc.free
			if tc.capacity != 0 {
				o.capacity += tc.capacity
				o.prev.CapacityBytes = o.capacity
			}
			o.resident = map[manifest.RevisionName]int64{name: 50_000 + tc.resident}
			o.inUse = map[manifest.RevisionName]int32{name: tc.inUse}
			o.lastWrite = o.now.Add(-tc.since)
			p := decide(o)
			if p.writeStatus != tc.want {
				t.Errorf("writeStatus %v, want %v", p.writeStatus, tc.want)
			}
			if p.status.FreeBytes != o.free || p.status.Revisions[0].ResidentBytes != o.resident[name] {
				t.Errorf("status has %d free and %d resident, want the exact %d and %d", p.status.FreeBytes, p.status.Revisions[0].ResidentBytes, o.free, o.resident[name])
			}
			if p.requeueAfter > idleInterval {
				t.Errorf("requeue after %s, want at most %s", p.requeueAfter, idleInterval)
			}
		})
	}
}

func TestBackoff(t *testing.T) {
	for failures, want := range map[int]time.Duration{1: 10 * time.Second, 2: 20 * time.Second, 5: 160 * time.Second, 6: retryMax, 40: retryMax} {
		if got := backoff(failures); got != want {
			t.Errorf("backoff(%d) = %v, want %v", failures, got, want)
		}
	}
}

// An Origin entry reads the revision's Hugging Face commit with the entry's credentials Secret, mirrored or not, and
// never probes the mirror.
func TestDecideOrigin(t *testing.T) {
	unmirrored, _ := testRevision(t, "unmirrored", false, 10)
	mirrored, _ := testRevision(t, "mirrored", true, 10, 20)
	revs := map[string]*v1alpha1.ModelRevision{"unmirrored": unmirrored, "mirrored": mirrored}
	hf := unmirrored.Spec.Source.HuggingFace
	for _, tc := range []struct {
		name  string
		entry v1alpha1.NodeRevision
		want  origin
	}{
		{"public", v1alpha1.NodeRevision{Name: "unmirrored", Source: v1alpha1.SourceOrigin}, origin{repo: hf.Repo, commit: hf.Commit}},
		{"gated", v1alpha1.NodeRevision{Name: "unmirrored", Source: v1alpha1.SourceOrigin, CredentialsSecret: "mw-cred-unmirrored"},
			origin{repo: hf.Repo, commit: hf.Commit, credentials: "mw-cred-unmirrored"}},
		{"source unset reads the origin, as the API server defaults it", v1alpha1.NodeRevision{Name: "unmirrored"}, origin{repo: hf.Repo, commit: hf.Commit}},
		{"mirrored before", v1alpha1.NodeRevision{Name: "mirrored", Source: v1alpha1.SourceOrigin}, origin{repo: hf.Repo, commit: hf.Commit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := decide(observed{spec: []v1alpha1.NodeRevision{tc.entry}, revisions: revs, now: t0})
			if got := phases(p.status); !slices.Equal(got, []string{tc.entry.Name + "=Fetching"}) {
				t.Fatalf("phases %v, want Fetching", got)
			}
			if len(p.start) != 1 || p.start[0].mirror != nil || !reflect.DeepEqual(p.start[0].origin, tc.want) {
				t.Fatalf("jobs %+v, want one reading %+v", p.start, tc.want)
			}
			if p.probe != nil {
				t.Errorf("probed the mirror with %s for an origin fetch", p.probe.file.Path)
			}
		})
	}

	// A mirror entry of a mirrored revision reads the mirror.
	p := decide(observed{spec: []v1alpha1.NodeRevision{{Name: "mirrored", Source: v1alpha1.SourceMirror}}, revisions: revs, now: t0})
	if len(p.start) != 1 || p.start[0].mirror == nil || p.start[0].mirror.URI() != testMirror || p.start[0].origin != (origin{}) {
		t.Errorf("jobs %+v, want one reading %s", p.start, testMirror)
	}
}

// A fetch whose entry moved to the other source, as when the mirror is turned on or off, is cancelled. After that,
// a revision placed for the mirror waits for it: the origin is not read.
func TestDecideCancelsAFetchWhoseSourceMoved(t *testing.T) {
	unmirrored, _ := testRevision(t, "unmirrored", false, 10)
	mirrored, _ := testRevision(t, "mirrored", true, 10)
	revs := map[string]*v1alpha1.ModelRevision{"unmirrored": unmirrored, "mirrored": mirrored}
	for _, tc := range []struct {
		name       string
		entry      v1alpha1.NodeRevision
		fromMirror bool
		cancel     bool
	}{
		{"origin fetch, entry now Mirror", v1alpha1.NodeRevision{Name: "unmirrored", Source: v1alpha1.SourceMirror}, false, true},
		{"mirror fetch, entry now Origin", v1alpha1.NodeRevision{Name: "mirrored", Source: v1alpha1.SourceOrigin}, true, true},
		{"origin fetch, entry still Origin", v1alpha1.NodeRevision{Name: "unmirrored", Source: v1alpha1.SourceOrigin}, false, false},
		{"mirror fetch, entry still Mirror", v1alpha1.NodeRevision{Name: "mirrored", Source: v1alpha1.SourceMirror}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := revName(t, tc.entry.Name)
			p := decide(observed{spec: []v1alpha1.NodeRevision{tc.entry}, revisions: revs, now: t0,
				fetches: map[manifest.RevisionName]fetchState{name: {running: true, fromMirror: tc.fromMirror, started: t0}}})
			if got := slices.Contains(p.cancel, name); got != tc.cancel {
				t.Errorf("cancelled %v, want %v", got, tc.cancel)
			}
			if got := phases(p.status); !slices.Equal(got, []string{tc.entry.Name + "=Fetching"}) || len(p.start) != 0 {
				t.Errorf("phases %v, %d jobs; want Fetching and no new job while the fetch runs", got, len(p.start))
			}
		})
	}

	p := decide(observed{spec: []v1alpha1.NodeRevision{{Name: "unmirrored", Source: v1alpha1.SourceMirror}}, revisions: revs, now: t0,
		fetches: map[manifest.RevisionName]fetchState{revName(t, "unmirrored"): {started: t0.Add(-time.Minute), ended: t0}}})
	if got := phases(p.status); !slices.Equal(got, []string{"unmirrored=Pending"}) || len(p.start) != 0 {
		t.Errorf("after the cancel: phases %v, %d jobs; want Pending and no job", got, len(p.start))
	}
}

// A 429 that names a delay is retried after that delay, whatever the backoff.
func TestDecideRetriesAfterTheOriginsDelay(t *testing.T) {
	rev, _ := testRevision(t, "gated", false, 10)
	limited := &source.RetryableError{Err: errors.New("hf: get: HTTP 429"), After: 30 * time.Second}
	o := observed{spec: []v1alpha1.NodeRevision{{Name: "gated", Source: v1alpha1.SourceOrigin}},
		revisions: map[string]*v1alpha1.ModelRevision{"gated": rev}, now: t0,
		fetches: map[manifest.RevisionName]fetchState{revName(t, "gated"): {err: limited, failures: 1, started: t0.Add(-time.Minute), ended: t0.Add(-5 * time.Second)}}}
	p := decide(o)
	if got := p.status.Revisions[0]; got.Phase != v1alpha1.PhaseFailed || got.Message != limited.Error() || len(p.start) != 0 || p.requeueAfter != 25*time.Second {
		t.Fatalf("status %+v, %d jobs, requeue %v; want Failed with %q, no job, requeue 25s", got, len(p.start), p.requeueAfter, limited)
	}
	o.now = t0.Add(25 * time.Second)
	if p := decide(o); len(p.start) != 1 {
		t.Errorf("after the delay: %d jobs, want the retry", len(p.start))
	}
}

// A revision starts only if what it has still to take fits above the floor, beside what running fetches have still to
// take. One that does not fit is Failed with the numbers, and decide looks again on the next pass.
func TestDecideKeepsTheFloor(t *testing.T) {
	big, _ := testRevision(t, "big", true, 10)
	small, _ := testRevision(t, "small", true, 10)
	running, _ := testRevision(t, "running", true, 10)
	revs := map[string]*v1alpha1.ModelRevision{"big": big, "small": small, "running": running}
	spec := func(ns ...string) []v1alpha1.NodeRevision {
		var out []v1alpha1.NodeRevision
		for _, n := range ns {
			out = append(out, v1alpha1.NodeRevision{Name: n, Source: v1alpha1.SourceMirror})
		}
		return out
	}
	unallocated := map[string]int64{"big": 700, "small": 100, "running": 300}
	for _, tc := range []struct {
		name    string
		spec    []v1alpha1.NodeRevision
		free    int64
		floor   int64
		fetches map[manifest.RevisionName]fetchState
		phases  []string
		start   []string
		// held is the message of the one Failed revision, if any.
		held string
	}{
		{name: "one byte short is not started", spec: spec("big"), free: 849, floor: 150,
			phases: []string{"big=Failed"}, held: fmt.Sprintf(msgNoRoom, 700, 699, 150)},
		{name: "an exact fit starts", spec: spec("big"), free: 850, floor: 150,
			phases: []string{"big=Fetching"}, start: []string{"big"}},
		{name: "of two placed together, the second waits for the room the first takes", spec: spec("big", "small"), free: 900, floor: 150,
			phases: []string{"big=Fetching", "small=Failed"}, start: []string{"big"}, held: fmt.Sprintf(msgNoRoom, 100, 50, 150)},
		{name: "a running fetch keeps the room it has still to take", spec: spec("running", "small"), free: 500, floor: 150,
			fetches: map[manifest.RevisionName]fetchState{revName(t, "running"): {running: true, fromMirror: true, started: t0}},
			phases:  []string{"running=Fetching", "small=Failed"}, held: fmt.Sprintf(msgNoRoom, 100, 50, 150)},
		{name: "a disk below the floor starts nothing", spec: spec("small"), free: 100, floor: 150,
			phases: []string{"small=Failed"}, held: fmt.Sprintf(msgNoRoom, 100, 0, 150)},
		{name: "with no floor, what fits in the free space starts", spec: spec("big"), free: 700,
			phases: []string{"big=Fetching"}, start: []string{"big"}},
		{name: "with no floor, what does not fit in the free space does not start", spec: spec("big"), free: 699,
			phases: []string{"big=Failed"}, held: fmt.Sprintf(msgNoRoom, 700, 699, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := decide(observed{spec: tc.spec, revisions: revs, mirrorProbed: true, now: t0, fetches: tc.fetches,
				capacity: 1000, free: tc.free, floor: tc.floor, unallocated: unallocated})
			var start []manifest.RevisionName
			for _, j := range p.start {
				start = append(start, j.name)
			}
			if got := phases(p.status); !slices.Equal(got, tc.phases) || !slices.Equal(names(start), tc.start) {
				t.Errorf("phases %v, started %v; want %v, %v", got, names(start), tc.phases, tc.start)
			}
			held := ""
			for _, st := range p.status.Revisions {
				if st.Phase == v1alpha1.PhaseFailed {
					held = st.Message
				}
			}
			if held != tc.held {
				t.Errorf("message %q, want %q", held, tc.held)
			}
		})
	}
	// A revision that has nothing left to take, its files all started, starts even below the floor.
	unallocated["small"] = 0
	if p := decide(observed{spec: spec("small"), revisions: revs, mirrorProbed: true, now: t0,
		capacity: 1000, free: 100, floor: 150, unallocated: unallocated}); len(p.start) != 1 {
		t.Errorf("phases %v; want the fetch started, as it takes no more space", phases(p.status))
	}
}

// Placement leaves its reserve free on a node, and the agent's floor is below the reserve, so the agent starts whatever
// placement puts on a node: the floor holds back no revision of a plan made from the node's own report.
func TestPlacementNeverHitsTheFloor(t *testing.T) {
	const capacity = 10000
	// The controller's --disk-reserve-percent and the chart's placement.diskReservePercent, by default.
	const reserve = 20
	nodes := []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: node},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}}
	var mrs []v1alpha1.ModelRevision
	var caches []v1alpha1.ModelCache
	revs := map[string]*v1alpha1.ModelRevision{}
	unallocated := map[string]int64{}
	for i, size := range []int{1000, 2500, 4000} {
		name := fmt.Sprintf("rev-%d", i)
		rev, m := testRevision(t, name, true, size)
		mrs = append(mrs, *rev)
		revs[name], unallocated[name] = rev, m.Size()
		caches = append(caches, v1alpha1.ModelCache{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name},
			Status: v1alpha1.ModelCacheStatus{ResolvedRevision: name}})
	}
	placedAll := false
	for free := int64(0); free <= capacity; free += 50 {
		nc := v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: node}, Status: v1alpha1.NodeCacheStatus{CapacityBytes: capacity, FreeBytes: free}}
		ch := placement.Plan(v1alpha1.SourceMirror, reserve, false, nodes, caches, mrs, []v1alpha1.NodeCache{nc}, t0)
		var spec []v1alpha1.NodeRevision
		if len(ch.NodeCaches) == 1 {
			spec = ch.NodeCaches[0].Revisions
		}
		placedAll = placedAll || len(spec) == len(mrs)
		p := decide(observed{spec: spec, revisions: revs, mirrorProbed: true, now: t0,
			capacity: capacity, free: free, floor: capacity * store.DefaultFloorPercent / 100, unallocated: unallocated})
		if len(p.start) != len(spec) {
			t.Errorf("with %d of %d free: placement placed %d revisions and the agent started %d; phases %v", free, capacity, len(spec), len(p.start), phases(p.status))
		}
	}
	if !placedAll {
		t.Error("no free space had placement place every revision")
	}
}
