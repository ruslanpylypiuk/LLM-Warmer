package nodecache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/warm"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// fakePulls is the node's pull readers as the agent's cache shows them. A start creates no reader in it: a test adds
// the reader the kubelet runs, as the cache shows a new pod only later.
type fakePulls struct {
	mu       sync.Mutex
	readers  []warm.Pull
	starts   []v1alpha1.ImageRef
	stops    []string
	startErr error
}

func (f *fakePulls) List(context.Context) ([]warm.Pull, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.readers), nil
}

func (f *fakePulls) Start(_ context.Context, ref v1alpha1.ImageRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, ref)
	return f.startErr
}

func (f *fakePulls) Stop(_ context.Context, r warm.Pull) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, r.Name)
	f.readers = slices.DeleteFunc(f.readers, func(x warm.Pull) bool { return x.UID == r.UID })
	return nil
}

// take returns the starts and stops since the last take.
func (f *fakePulls) take() (starts []v1alpha1.ImageRef, stops []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	starts, stops, f.starts, f.stops = f.starts, f.stops, nil, nil
	return starts, stops
}

// set replaces the reader of r.Ref, or adds it.
func (f *fakePulls) set(r warm.Pull) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readers = slices.DeleteFunc(f.readers, func(x warm.Pull) bool { return x.Ref == r.Ref })
	f.readers = append(f.readers, r)
}

func img(i int) v1alpha1.ImageRef {
	return v1alpha1.ImageRef(fmt.Sprintf("registry.example.com/engine@sha256:%064x", i))
}

// running is the reader of ref, created now and waiting for the kubelet's pull.
func (e *env) running(ref v1alpha1.ImageRef) warm.Pull {
	return warm.Pull{Name: warm.PullPodName(node, ref), UID: types.UID("uid-" + e.now.Format(time.RFC3339Nano)), Ref: ref,
		Created: e.now, Message: "ContainerCreating"}
}

// started is r once the kubelet has pulled the image and started its container, after it was created.
func started(r warm.Pull, after time.Duration) warm.Pull {
	r.StartedAt, r.Message = r.Created.Add(after), ""
	return r
}

// succeeded is r once its container, started after it was created, has ended well.
func succeeded(r warm.Pull, after time.Duration) warm.Pull {
	r = started(r, after)
	r.Ended = true
	return r
}

func failed(r warm.Pull, msg string) warm.Pull {
	r.Ended, r.Message = true, msg
	return r
}

func (e *env) setImages(refs ...v1alpha1.ImageRef) {
	e.t.Helper()
	nc := e.nodeCache()
	nc.Spec.Images = nil
	for _, r := range refs {
		nc.Spec.Images = append(nc.Spec.Images, v1alpha1.NodeImage{Ref: r, PlacedAt: metav1.NewTime(t0)})
	}
	if err := e.c.Update(e.t.Context(), nc); err != nil {
		e.t.Fatal(err)
	}
}

// pull runs one pass at the current time and returns what it asked of the readers.
func (e *env) pull() (starts []v1alpha1.ImageRef, stops []string, res ctrl.Result) {
	e.t.Helper()
	res, err := e.r.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
	if err != nil {
		e.t.Fatal(err)
	}
	starts, stops = e.pulls.take()
	return starts, stops, res
}

func (e *env) images() []v1alpha1.NodeImageStatus {
	e.t.Helper()
	return e.nodeCache().Status.Images
}

func (e *env) events() []string {
	var out []string
	for {
		select {
		case ev := <-e.rec.Events:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func wantImages(t *testing.T, got []v1alpha1.NodeImageStatus, want ...v1alpha1.NodeImageStatus) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("status.images = %+v\nwant            %+v", got, want)
	}
}

// A listed image gets a reader at once. It is Pulling until the reader's container starts, then Present with the time
// from the reader's create to that start, without waiting for the reader to end, and the reader goes once the status
// says so.
func TestListedImageIsPulledAndItsReaderDeleted(t *testing.T) {
	e := newEnv(t)
	e.setImages(img(1))
	starts, _, _ := e.pull()
	if !slices.Equal(starts, []v1alpha1.ImageRef{img(1)}) {
		t.Fatalf("starts = %v, want the listed image", starts)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePulling})

	// The next pass, before the cache shows the reader, starts it again; the create finds it.
	e.now = e.now.Add(time.Second)
	if starts, _, _ := e.pull(); len(starts) != 1 {
		t.Errorf("starts before the cache shows the reader = %v, want one more", starts)
	}
	r := e.running(img(1))
	e.pulls.set(r)
	e.now = e.now.Add(time.Minute)
	starts, stops, res := e.pull()
	if len(starts) != 0 || len(stops) != 0 {
		t.Errorf("with the reader running: starts %v, stops %v; want none", starts, stops)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePulling})
	if res.RequeueAfter > idleInterval {
		t.Errorf("requeue after %v, want at most %v", res.RequeueAfter, idleInterval)
	}
	if ev := e.events(); len(ev) != 0 {
		t.Errorf("events while pulling = %q, want none", ev)
	}

	r = started(r, 41600*time.Millisecond)
	e.pulls.set(r)
	_, stops, _ = e.pull()
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 42})
	if !slices.Equal(stops, []string{r.Name}) {
		t.Errorf("stops = %v, want the reader whose container started", stops)
	}
	if ev := e.events(); len(ev) != 1 || !strings.HasPrefix(ev[0], "Normal ImagePulled Image "+string(img(1))+" is on the node, 42s") {
		t.Errorf("events = %q, want one ImagePulled", ev)
	}

	// The reader stays Terminating while the runtime cleans up its container, then ends: Present stays, with no second
	// reader, delete or event.
	r.Deleting = true
	for _, rd := range []warm.Pull{r, succeeded(r, 41600*time.Millisecond)} {
		e.pulls.set(rd)
		e.now = e.now.Add(time.Minute)
		starts, stops, _ = e.pull()
		if len(starts) != 0 || len(stops) != 0 || len(e.events()) != 0 {
			t.Errorf("with the reader Terminating, ended %v: starts %v, stops %v; want none, and no event", rd.Ended, starts, stops)
		}
		wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 42})
	}
	e.pulls.readers = nil

	// Present stays, with no reader and no event.
	e.now = e.now.Add(time.Hour)
	starts, stops, _ = e.pull()
	if len(starts) != 0 || len(stops) != 0 || len(e.events()) != 0 {
		t.Errorf("after Present: starts %v, stops %v; want none, and no event", starts, stops)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 42})
}

// Once a reader's container has started, the image is Present however the reader ends: it may fail, be evicted or
// pass its deadline, its container may show Waiting again or be lost by the kubelet, and the agent may restart before
// its delete. None makes the image Failed, starts a second reader or sends a second Event.
func TestStartedReaderKeepsPresentHoweverItEnds(t *testing.T) {
	lost := func(r warm.Pull) warm.Pull {
		r.StartedAt, r.Message = time.Time{}, "ContainerCreating"
		return r
	}
	for _, tc := range []struct {
		name  string
		after func(warm.Pull) warm.Pull
	}{
		{"fails or is evicted", func(r warm.Pull) warm.Pull { r.Ended = true; return r }},
		{"runs past the deadline", func(r warm.Pull) warm.Pull { return r }},
		{"shows Waiting again", lost},
		{"ends, and the kubelet lost its start", func(r warm.Pull) warm.Pull {
			r = lost(r)
			r.Ended, r.Message = true, "The container could not be located when the pod was terminated"
			return r
		}},
	} {
		for _, deleting := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, deleting %v", tc.name, deleting), func(t *testing.T) {
				e := newEnv(t)
				e.setImages(img(1))
				e.pull()
				r := started(e.running(img(1)), 3*time.Second)
				e.pulls.set(r)
				e.now = e.now.Add(5 * time.Second)
				e.pull()
				if ev := e.events(); len(ev) != 1 {
					t.Fatalf("events = %q, want one ImagePulled", ev)
				}
				// Not deleting: the agent restarted between its status write and the delete.
				r.Deleting = deleting
				e.pulls.set(tc.after(r))
				e.now = r.Created.Add(time.Hour)
				starts, stops, _ := e.pull()
				wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 3})
				var want []string
				if !deleting {
					want = []string{r.Name}
				}
				if len(starts) != 0 || !slices.Equal(stops, want) {
					t.Errorf("starts %v, stops %v; want no start, and stops %v", starts, stops, want)
				}
				if ev := e.events(); len(ev) != 0 {
					t.Errorf("events = %q, want none", ev)
				}
			})
		}
	}
}

// A reader seen only once it has ended, as when the agent was away or the cache folded its updates, is Present if its
// container started, however it ended, with the time to that start.
func TestReaderSeenOnlyAtItsEndIsPresentIfItStarted(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(warm.Pull) warm.Pull
		want v1alpha1.NodeImageStatus
	}{
		{"ended after its start", func(r warm.Pull) warm.Pull { return succeeded(r, 7*time.Second) },
			v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 7}},
		{"ended with no start", func(r warm.Pull) warm.Pull { return failed(r, "DeadlineExceeded") },
			v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed, Message: "DeadlineExceeded"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.setImages(img(1))
			e.pull()
			r := e.running(img(1))
			e.pulls.set(tc.end(r))
			e.now = e.now.Add(time.Minute)
			_, stops, _ := e.pull()
			wantImages(t, e.images(), tc.want)
			if !slices.Equal(stops, []string{r.Name}) {
				t.Errorf("stops = %v, want the reader", stops)
			}
			if ev := e.events(); len(ev) != 1 {
				t.Errorf("events = %q, want one", ev)
			}
		})
	}
}

// A reader that fails gives Failed with its message, once, and the image is pulled again after the fetch's backoff:
// 10 s, then 20 s. It stays Failed while the retries run, and a retry that succeeds makes it Present.
func TestFailedPullIsRetriedAfterABackoff(t *testing.T) {
	e := newEnv(t)
	e.setImages(img(1))
	e.pull()
	r := e.running(img(1))
	const msg = `ErrImagePull: failed to pull and unpack image: not found`
	e.pulls.set(failed(r, msg))
	_, stops, res := e.pull()
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed, Message: msg})
	if !slices.Equal(stops, []string{r.Name}) {
		t.Errorf("stops = %v, want the failed reader", stops)
	}
	if ev := e.events(); len(ev) != 1 || ev[0] != "Warning ImagePullFailed Image "+string(img(1))+": "+msg {
		t.Errorf("events = %q, want one ImagePullFailed", ev)
	}
	if res.RequeueAfter != 10*time.Second {
		t.Errorf("requeue after %v, want the 10s backoff", res.RequeueAfter)
	}

	e.now = e.now.Add(9 * time.Second)
	if starts, _, _ := e.pull(); len(starts) != 0 {
		t.Errorf("starts within the backoff = %v, want none", starts)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed, Message: msg})

	e.now = e.now.Add(time.Second)
	if starts, _, _ := e.pull(); len(starts) != 1 {
		t.Errorf("starts after the backoff = %v, want one", starts)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed, Message: msg})
	r = e.running(img(1))
	e.pulls.set(r)
	e.now = e.now.Add(time.Second)
	e.pull()
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed, Message: msg})

	e.pulls.set(failed(r, msg))
	e.pull()
	// The cache still shows the failed reader: it counts once.
	e.pulls.set(failed(r, msg))
	e.pull()
	if ev := e.events(); len(ev) != 1 {
		t.Errorf("events = %q, want one for the second failure", ev)
	}
	e.pulls.take()
	e.now = e.now.Add(19 * time.Second)
	if starts, _, _ := e.pull(); len(starts) != 0 {
		t.Errorf("starts 19s after a second failure = %v, want none", starts)
	}
	e.now = e.now.Add(time.Second)
	if starts, _, _ := e.pull(); len(starts) != 1 {
		t.Errorf("starts 20s after a second failure = %v, want one", starts)
	}

	// Present ends the backoff: a later failure waits 10 s again.
	r = e.running(img(1))
	e.pulls.set(r)
	e.pull()
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed, Message: msg})
	e.pulls.set(succeeded(r, time.Second))
	e.pull()
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 1})
	if got := e.r.pullFailures; len(got) != 0 {
		t.Errorf("failures after Present = %+v, want none", got)
	}
}

// A reader that cannot be created may be a passing API error: once a create works, the image is Pulling, as long as
// no reader of it has failed. After a reader failed, a create error and the create after it say Failed.
func TestCreateErrorsShowPullingOnlyBeforeAReaderFailed(t *testing.T) {
	e := newEnv(t)
	e.pulls.startErr = errors.New("the server is currently unable to handle the request")
	e.setImages(img(1))
	e.pull()
	if st := e.images(); len(st) != 1 || st[0].Phase != v1alpha1.ImageFailed {
		t.Fatalf("status.images = %+v, want Failed for the create error", st)
	}
	e.pulls.startErr = nil
	e.now = e.now.Add(10 * time.Second)
	if starts, _, _ := e.pull(); len(starts) != 1 {
		t.Fatalf("starts after the backoff = %v, want one", starts)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePulling})

	const msg = "ErrImagePull: not found"
	e.pulls.set(failed(e.running(img(1)), msg))
	e.pull()
	e.pulls.take()
	e.pulls.startErr = errors.New("the server is currently unable to handle the request")
	e.now = e.now.Add(20 * time.Second)
	e.pull()
	if st := e.images(); len(st) != 1 || st[0].Phase != v1alpha1.ImageFailed || !strings.HasPrefix(st[0].Message, msgPullCreate) {
		t.Fatalf("status.images = %+v, want Failed for the create error", st)
	}
	e.pulls.startErr = nil
	e.now = e.now.Add(40 * time.Second)
	if starts, _, _ := e.pull(); len(starts) != 1 {
		t.Fatalf("starts after the backoff = %v, want one", starts)
	}
	if st := e.images(); len(st) != 1 || st[0].Phase != v1alpha1.ImageFailed {
		t.Errorf("status.images = %+v, want Failed: a reader of the image has failed", st)
	}
}

// A reader whose container has not started by the deadline, such as one whose image the kubelet cannot pull, is
// Failed and deleted, so the taint does not wait for it.
func TestPullThatOutlivesTheDeadlineFails(t *testing.T) {
	e := newEnv(t)
	e.setImages(img(1))
	e.pull()
	r := e.running(img(1))
	r.Message = "ImagePullBackOff: Back-off pulling image"
	e.pulls.set(r)

	e.now = r.Created.Add(15*time.Minute - time.Second)
	_, stops, res := e.pull()
	if len(stops) != 0 || res.RequeueAfter != time.Second {
		t.Errorf("a second before the deadline: stops %v, requeue after %v; want none and 1s", stops, res.RequeueAfter)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePulling})

	e.now = r.Created.Add(15 * time.Minute)
	_, stops, _ = e.pull()
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed,
		Message: "not Present 15m0s after the reader was created: ImagePullBackOff: Back-off pulling image"})
	if !slices.Equal(stops, []string{r.Name}) {
		t.Errorf("stops = %v, want the reader past its deadline", stops)
	}
}

// A reader deleted before its container started that stays Terminating, as one whose kubelet does not finish its
// delete, fails at the deadline like a reader that waits, once, and is not deleted again.
func TestTerminatingReaderFailsAtTheDeadline(t *testing.T) {
	e := newEnv(t)
	e.setImages(img(1))
	e.pull()
	r := e.running(img(1))
	r.Deleting = true
	e.pulls.set(r)

	e.now = r.Created.Add(15*time.Minute - time.Second)
	_, _, res := e.pull()
	if res.RequeueAfter != time.Second {
		t.Errorf("a second before the deadline: requeue after %v, want 1s", res.RequeueAfter)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePulling})

	e.now = r.Created.Add(15 * time.Minute)
	_, stops, _ := e.pull()
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed,
		Message: "not Present 15m0s after the reader was created: ContainerCreating"})
	if len(stops) != 0 {
		t.Errorf("stops = %v, want none: the reader is being deleted", stops)
	}
	e.now = e.now.Add(time.Second)
	e.pull()
	if ev := e.events(); len(ev) != 1 || !strings.HasPrefix(ev[0], "Warning ImagePullFailed") {
		t.Errorf("events = %q, want one ImagePullFailed", ev)
	}
}

// A reader the API server refuses, as on a cluster without image volumes, gives Failed with the API server's message
// at once, within the bound of the message field, and the create is tried again after the backoff.
func TestRefusedReaderFails(t *testing.T) {
	e := newEnv(t)
	// The API server drops the image volume when its feature gate is off.
	e.pulls.startErr = errors.New(`Pod "mw-image-0123456789ab-01234567" is invalid: spec.volumes[0]: Required value: must specify a volume type`)
	e.setImages(img(1))
	starts, _, _ := e.pull()
	if len(starts) != 1 {
		t.Fatalf("starts = %v, want one", starts)
	}
	st := e.images()
	if len(st) != 1 || st[0].Phase != v1alpha1.ImageFailed || !strings.HasPrefix(st[0].Message, "create the pull reader: …") ||
		!strings.HasSuffix(st[0].Message, "spec.volumes[0]: Required value: must specify a volume type") ||
		utf8.RuneCountInString(st[0].Message) != maxImageMessage {
		t.Errorf("status.images = %+v, want Failed with the end of the create's error in %d characters", st, maxImageMessage)
	}
	if ev := e.events(); len(ev) != 1 || !strings.HasPrefix(ev[0], "Warning ImagePullFailed") {
		t.Errorf("events = %q, want one ImagePullFailed", ev)
	}
	e.now = e.now.Add(5 * time.Second)
	if starts, _, _ := e.pull(); len(starts) != 0 {
		t.Errorf("starts within the backoff = %v, want none", starts)
	}
	e.now = e.now.Add(5 * time.Second)
	if starts, _, _ := e.pull(); len(starts) != 1 {
		t.Errorf("starts after the backoff = %v, want one", starts)
	}
	if got := e.r.pullFailures[img(1)].n; got != 2 {
		t.Errorf("failures = %d, want 2", got)
	}
}

// A reader of an image the spec does not list is deleted: one a previous agent left, and one whose image left the
// spec. The image's row goes with it.
func TestReadersOfUnlistedImagesAreDeleted(t *testing.T) {
	e := newEnv(t)
	listed, left := e.running(img(1)), e.running(img(2))
	left.UID = "uid-left"
	noImage := warm.Pull{Name: "mw-image-other", UID: "uid-no-image", Created: e.now}
	deleting := warm.Pull{Name: "mw-image-deleting", UID: "uid-deleting", Ref: img(3), Deleting: true}
	e.pulls.readers = []warm.Pull{listed, left, noImage, deleting}
	e.setImages(img(1))
	starts, stops, _ := e.pull()
	if len(starts) != 0 {
		t.Errorf("starts = %v, want none: the listed image's reader runs", starts)
	}
	if !slices.Equal(stops, []string{left.Name, noImage.Name}) {
		t.Errorf("stops = %v, want the reader of the unlisted image and the one without an image", stops)
	}

	e.setImages()
	e.now = e.now.Add(time.Second)
	_, stops, _ = e.pull()
	if !slices.Equal(stops, []string{listed.Name}) {
		t.Errorf("stops after the image left the spec = %v, want its reader", stops)
	}
	if st := e.images(); len(st) != 0 {
		t.Errorf("status.images = %+v, want none", st)
	}
}

// After a restart the agent keeps Present from its status, so it starts no reader for an image it has, and adopts the
// readers that run. A Failed image is pulled again at once, as the backoff lived in the previous agent, and stays
// Failed while it is.
func TestRestartKeepsPresentAndAdoptsReaders(t *testing.T) {
	e := newEnv(t)
	nc := e.nodeCache()
	nc.Status.Images = []v1alpha1.NodeImageStatus{
		{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 30},
		{Ref: img(2), Phase: v1alpha1.ImagePulling},
		{Ref: img(3), Phase: v1alpha1.ImageFailed, Message: "ErrImagePull"},
		{Ref: img(4), Phase: v1alpha1.ImagePulling},
		{Ref: img(5), Phase: v1alpha1.ImagePulling},
	}
	if err := e.c.Status().Update(t.Context(), nc); err != nil {
		t.Fatal(err)
	}
	e.setImages(img(1), img(2), img(3), img(4), img(5))
	r2 := e.running(img(2))
	r4 := succeeded(e.running(img(4)), 3*time.Second)
	r4.UID = "uid-4"
	r5 := started(e.running(img(5)), 4*time.Second)
	r5.UID = "uid-5"
	e.pulls.readers = []warm.Pull{r2, r4, r5}

	starts, stops, _ := e.pull()
	if !slices.Equal(starts, []v1alpha1.ImageRef{img(3)}) {
		t.Errorf("starts = %v, want only the Failed image", starts)
	}
	if !slices.Equal(stops, []string{r4.Name, r5.Name}) {
		t.Errorf("stops = %v, want the readers that started while no agent ran", stops)
	}
	wantImages(t, e.images(),
		v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 30},
		v1alpha1.NodeImageStatus{Ref: img(2), Phase: v1alpha1.ImagePulling},
		v1alpha1.NodeImageStatus{Ref: img(3), Phase: v1alpha1.ImageFailed, Message: "ErrImagePull"},
		v1alpha1.NodeImageStatus{Ref: img(4), Phase: v1alpha1.ImagePresent, PullSeconds: 3},
		v1alpha1.NodeImageStatus{Ref: img(5), Phase: v1alpha1.ImagePresent, PullSeconds: 4},
	)
	if ev := e.events(); len(ev) != 2 || !strings.HasPrefix(ev[0], "Normal ImagePulled Image "+string(img(4))) ||
		!strings.HasPrefix(ev[1], "Normal ImagePulled Image "+string(img(5))) {
		t.Errorf("events = %q, want one ImagePulled for each reader that started", ev)
	}
}

// The pass after a pull's status write may read a NodeCache from before the write, as the delete of the started
// reader wakes it first. The agent goes by the images it wrote, so it starts no second pull and sends no second Event.
func TestStaleNodeCacheAfterAPullIsWritten(t *testing.T) {
	e := newEnv(t)
	e.setImages(img(1))
	e.pull()
	r := e.running(img(1))
	e.pulls.set(r)
	e.now = e.now.Add(time.Second)
	e.pull()
	stale := e.nodeCache()
	e.pulls.set(succeeded(r, 5*time.Second))
	e.pull()
	e.events()

	e.stale = stale
	e.now = e.now.Add(time.Second)
	starts, _, _ := e.pull()
	e.stale = nil
	if len(starts) != 0 {
		t.Errorf("starts with a NodeCache from before the write = %v, want none", starts)
	}
	if ev := e.events(); len(ev) != 0 {
		t.Errorf("events = %q, want none", ev)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 5})
}

// A NodeCache that is deleted and created again is another object: its own status counts, not what the agent wrote
// to the one before.
func TestNewNodeCacheIsNotShadowedByTheLastWrite(t *testing.T) {
	e := newEnv(t)
	e.setImages(img(1))
	e.pull()
	e.pulls.set(succeeded(e.running(img(1)), 5*time.Second))
	e.pull()
	e.events()

	old := e.nodeCache()
	if err := e.c.Delete(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	nc := &v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: node, UID: "uid-nodecache-2"}, Spec: old.Spec}
	if err := e.c.Create(t.Context(), nc); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(time.Second)
	if starts, _, _ := e.pull(); !slices.Equal(starts, []v1alpha1.ImageRef{img(1)}) {
		t.Errorf("starts for the new NodeCache = %v, want the image", starts)
	}
}

// eventSink is an Events API that keeps the Events created, and counts the patches that grow a series.
type eventSink struct {
	mu      sync.Mutex
	created []*eventsv1.Event
	patches int
}

func (s *eventSink) Create(_ context.Context, e *eventsv1.Event) (*eventsv1.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.created = append(s.created, e.DeepCopy())
	return e, nil
}

func (s *eventSink) Update(_ context.Context, e *eventsv1.Event) (*eventsv1.Event, error) {
	return e, nil
}

func (s *eventSink) Patch(_ context.Context, e *eventsv1.Event, _ []byte) (*eventsv1.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.patches++
	return e, nil
}

// Two pulls that end in one pass give two Events, each with its own message. The recorder folds Events of one reason
// on one version of the NodeCache into a series that keeps the first one's message, unless they name different
// readers.
func TestEachPullHasItsOwnEvent(t *testing.T) {
	e := newEnv(t)
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	sink := &eventSink{}
	b := events.NewBroadcaster(sink)
	if err := b.StartRecordingToSinkWithContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Shutdown)
	e.r.cfg.Events = b.NewRecorder(scheme, "modelwarm-agent")

	e.setImages(img(1), img(2))
	e.pull()
	r1, r2 := e.running(img(1)), e.running(img(2))
	r1.UID, r2.UID = "uid-reader-1", "uid-reader-2"
	e.pulls.set(succeeded(r1, time.Second))
	e.pulls.set(succeeded(r2, 2*time.Second))
	e.pull()

	var created []*eventsv1.Event
	for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(10 * time.Millisecond) {
		sink.mu.Lock()
		created = slices.Clone(sink.created)
		sink.mu.Unlock()
		if len(created) == 2 {
			break
		}
	}
	slices.SortFunc(created, func(a, b *eventsv1.Event) int { return strings.Compare(a.Note, b.Note) })
	if len(created) != 2 {
		t.Fatalf("Events created = %d, and %d series patches; want one Event for each pull", len(created), sink.patches)
	}
	for i, r := range []warm.Pull{r1, r2} {
		ev := created[i]
		if !strings.HasPrefix(ev.Note, "Image "+string(r.Ref)+" is on the node") || ev.Related == nil ||
			ev.Related.Kind != "Pod" || ev.Related.Name != r.Name || ev.Related.UID != r.UID || ev.Related.Namespace != agentNS {
			t.Errorf("Event %d: note %q, related %+v; want the pull of %s, related to its reader %s", i, ev.Note, ev.Related, r.Ref, r.UID)
		}
	}
}

// An agent without a puller fails each image at once, so placement does not keep the taint for it.
func TestAgentWithoutAPullerFailsEveryImage(t *testing.T) {
	e := newEnv(t)
	e.r.cfg.Pulls = nil
	e.setImages(img(1))
	e.pull()
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImageFailed, Message: msgNoPuller})
}

// A pull that ended is reported, and its reader deleted, only once the status says so. A status write that fails
// keeps the reader for the next pass, which reports it once.
func TestPullIsReportedOnceTheStatusSaysSo(t *testing.T) {
	e := newEnv(t)
	e.setImages(img(1))
	e.pull()
	r := succeeded(e.running(img(1)), 5*time.Second)
	e.pulls.set(r)

	e.failStatus = true
	if _, err := e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}}); err == nil {
		t.Fatal("no error from a failed status write")
	}
	if _, stops := e.pulls.take(); len(stops) != 0 || len(e.events()) != 0 {
		t.Errorf("with the status write refused: stops %v; want none, and no event", stops)
	}

	e.failStatus = false
	_, stops, _ := e.pull()
	if !slices.Equal(stops, []string{r.Name}) || len(e.events()) != 1 {
		t.Errorf("after the status write: stops %v; want the reader, and one event", stops)
	}
	wantImages(t, e.images(), v1alpha1.NodeImageStatus{Ref: img(1), Phase: v1alpha1.ImagePresent, PullSeconds: 5})
}

// A pull's new phase is written at once, while a fetch runs and the status was written less than progressInterval
// ago: placement's warming taint waits for it.
func TestDecideWritesAPullAtOnce(t *testing.T) {
	name := manifest.RevisionName{}
	o := observed{
		fetches: map[manifest.RevisionName]fetchState{name: {running: true}},
		images:  []v1alpha1.NodeImage{{Ref: img(1)}}, pulling: true, pullDeadline: 15 * time.Minute,
		lastWrite: t0, now: t0.Add(time.Second),
	}
	if p := decide(o); !p.writeStatus || len(p.startPulls) != 1 {
		t.Errorf("writeStatus %v, startPulls %v; want a write and a start", p.writeStatus, p.startPulls)
	}
	o.prev.Images = []v1alpha1.NodeImageStatus{{Ref: img(1), Phase: v1alpha1.ImagePulling}}
	o.pulls = []warm.Pull{{Name: "r", Ref: img(1), Created: t0}}
	o.capacity = 1
	if p := decide(o); p.writeStatus {
		t.Errorf("writeStatus with only the capacity changed, %v after the last write: want the rate limit", o.now.Sub(o.lastWrite))
	}
}
