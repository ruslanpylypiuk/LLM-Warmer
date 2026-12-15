package nodecache

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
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
