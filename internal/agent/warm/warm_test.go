package warm

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/csi"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const (
	node      = "gpu-node-1"
	namespace = "modelwarm-system-node"
	storeDir  = "/var/lib/modelwarm"
	hostDir   = "/mnt/nvme/modelwarm"
)

// fakeStore holds complete revisions with a fixed residency.
type fakeStore struct {
	mu       sync.Mutex
	resident map[manifest.RevisionName][2]int64 // resident, total
	// gate, when set, holds every Resident call until it is closed, so a start can be caught halfway.
	gate chan struct{}
}

func (s *fakeStore) Path(rev manifest.RevisionName) (string, error) {
	return filepath.Join(storeDir, "revisions", rev.String()), nil
}

func (s *fakeStore) Resident(rev manifest.RevisionName) (int64, int64, error) {
	if s.gate != nil {
		<-s.gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.resident[rev]
	return r[0], r[1], nil
}

type env struct {
	t        *testing.T
	scheme   *runtime.Scheme
	c        client.Client
	st       *fakeStore
	rec      *events.FakeRecorder
	w        *Warmer
	notified atomic.Int32
}

func rev(t *testing.T, name string) manifest.RevisionName {
	t.Helper()
	r, err := manifest.ParseRevisionName(name)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// newEnv has a NodeCache listing hf-on (warm: OnMount) and hf-off (warm: None), both 10 GB with nothing resident.
func newEnv(t *testing.T) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	nc := &v1alpha1.NodeCache{ObjectMeta: metav1.ObjectMeta{Name: node}, Spec: v1alpha1.NodeCacheSpec{Revisions: []v1alpha1.NodeRevision{
		{Name: "hf-on", AuthorizedNamespaces: []string{"team-a"}, Warm: v1alpha1.WarmOnMount},
		{Name: "hf-off", AuthorizedNamespaces: []string{"team-a"}, Warm: v1alpha1.WarmNone},
	}}}
	e := &env{t: t, scheme: scheme, rec: events.NewFakeRecorder(10), st: &fakeStore{resident: map[manifest.RevisionName][2]int64{
		rev(t, "hf-on"): {0, 10e9}, rev(t, "hf-off"): {0, 10e9},
	}}}
	// The API server gives each object it creates a UID.
	e.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc).WithStatusSubresource(&corev1.Pod{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			obj.SetUID(uuid.NewUUID())
			return c.Create(ctx, obj, opts...)
		}}).Build()
	e.w = e.newWarmer(e.c)
	return e
}

// newWarmer is a Warmer that reads and writes through c.
func (e *env) newWarmer(c client.Client) *Warmer {
	return New(e.t.Context(), c, e.st, e.rec, func() { e.notified.Add(1) },
		Config{NodeName: node, Namespace: namespace, Image: "registry.example/agent:v1", StoreDir: storeDir, HostStoreDir: hostDir},
		logr.Discard())
}

// lagClient writes to the API server and reads from the agent's cache of it, which only sync brings up to date, as
// an informer trails the API server.
type lagClient struct {
	client.Client
	scheme *runtime.Scheme
	mu     sync.Mutex
	cache  client.Client
}

func (c *lagClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cache.Get(ctx, key, obj, opts...)
}

func (c *lagClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cache.List(ctx, list, opts...)
}

// sync makes the cache show what the API server holds.
func (c *lagClient) sync(t *testing.T) {
	t.Helper()
	var pods corev1.PodList
	var ncs v1alpha1.NodeCacheList
	if err := c.Client.List(t.Context(), &pods); err != nil {
		t.Fatal(err)
	}
	if err := c.Client.List(t.Context(), &ncs); err != nil {
		t.Fatal(err)
	}
	var objs []client.Object
	for i := range pods.Items {
		objs = append(objs, &pods.Items[i])
	}
	for i := range ncs.Items {
		objs = append(objs, &ncs.Items[i])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cache = fake.NewClientBuilder().WithScheme(c.scheme).WithObjects(objs...).Build()
}

// lag gives the env a Warmer that reads through a cache of the API server that only the returned client's sync
// brings up to date.
func (e *env) lag() *lagClient {
	e.t.Helper()
	c := &lagClient{Client: e.c, scheme: e.scheme}
	c.sync(e.t)
	e.w = e.newWarmer(c)
	return c
}

// wantReaders checks how many readers Readers counts for rev.
func (e *env) wantReaders(name string, want int32, when string) {
	e.t.Helper()
	n, err := e.w.Readers()
	if err != nil {
		e.t.Fatal(err)
	}
	if n[rev(e.t, name)] != want {
		e.t.Errorf("Readers %s = %d for %s, want %d", when, n[rev(e.t, name)], name, want)
	}
}

// publish tells the warmer of n concurrent publishes of rev and waits for their starts.
func (e *env) publish(name string, n int) {
	e.t.Helper()
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			e.w.OnPublish(context.Background(), rev(e.t, name), csi.PodInfo{Namespace: "team-a", Name: "vllm-" + string(rune('a'+i))})
		})
	}
	wg.Wait()
	e.w.starts.Wait()
}

func (e *env) readers() []corev1.Pod {
	e.t.Helper()
	var pods corev1.PodList
	if err := e.c.List(e.t.Context(), &pods, client.InNamespace(namespace)); err != nil {
		e.t.Fatal(err)
	}
	return pods.Items
}

func TestConcurrentPublishesStartOneReader(t *testing.T) {
	e := newEnv(t)
	e.publish("hf-on", 20)
	pods := e.readers()
	if len(pods) != 1 || pods[0].Name != PodName(node, rev(t, "hf-on")) {
		t.Fatalf("reader pods = %v, want one named %s", names(pods), PodName(node, rev(t, "hf-on")))
	}
	// A publish while the reader runs starts nothing more.
	e.publish("hf-on", 1)
	if n := len(e.readers()); n != 1 {
		t.Errorf("after another publish, %d reader pods, want 1", n)
	}
}

func TestPublishStartsNoReader(t *testing.T) {
	for _, tc := range []struct {
		name, rev string
		resident  int64
	}{
		{"warm None", "hf-off", 0},
		{"95% resident", "hf-on", 9.5e9},
		{"not in the NodeCache spec", "hf-gone", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.st.resident[rev(t, "hf-on")] = [2]int64{tc.resident, 10e9}
			e.publish(tc.rev, 3)
			if pods := e.readers(); len(pods) != 0 {
				t.Errorf("reader pods = %v, want none", names(pods))
			}
			// The start held the revision while it ran, which may have kept the agent from removing it.
			e.wantReaders(tc.rev, 0, "once the starts ended")
			if e.notified.Load() == 0 {
				t.Errorf("agent not notified when the starts let go of %s, so a removal they held back waits for the next pass", tc.rev)
			}
		})
	}
}

func TestMostlyColdRevisionIsWarmed(t *testing.T) {
	e := newEnv(t)
	e.st.resident[rev(t, "hf-on")] = [2]int64{9.4e9, 10e9}
	e.publish("hf-on", 1)
	if n := len(e.readers()); n != 1 {
		t.Errorf("%d reader pods at 94%% resident, want 1", n)
	}
}

func TestReaderPodSpec(t *testing.T) {
	e := newEnv(t)
	e.publish("hf-on", 1)
	pods := e.readers()
	if len(pods) != 1 {
		t.Fatalf("reader pods = %v, want 1", names(pods))
	}
	p := pods[0]
	s := p.Spec
	if s.NodeName != node {
		t.Errorf("nodeName = %q, want %q", s.NodeName, node)
	}
	if s.RestartPolicy != corev1.RestartPolicyNever || s.ActiveDeadlineSeconds == nil || *s.ActiveDeadlineSeconds <= 0 {
		t.Errorf("restartPolicy %q, activeDeadlineSeconds %v, want Never and a deadline", s.RestartPolicy, s.ActiveDeadlineSeconds)
	}
	if len(s.Tolerations) != 1 || s.Tolerations[0] != (corev1.Toleration{Operator: corev1.TolerationOpExists}) {
		t.Errorf("tolerations = %+v, want one that tolerates every taint", s.Tolerations)
	}
	// The agent runs in another namespace, and the garbage collector deletes a pod whose owner is not in its own.
	if len(p.OwnerReferences) != 0 {
		t.Errorf("ownerReferences = %+v, want none", p.OwnerReferences)
	}
	if p.Labels[LabelRevision] != "hf-on" {
		t.Errorf("labels = %v, want %s=hf-on", p.Labels, LabelRevision)
	}
	if len(s.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(s.Containers))
	}
	c := s.Containers[0]
	if c.Image != "registry.example/agent:v1" || strings.Join(c.Args, " ") != "warm --dir=/model --result-file=/dev/termination-log" || len(c.Command) != 0 {
		t.Errorf("image %q command %q args %q, want the agent image's entrypoint running warm", c.Image, c.Command, c.Args)
	}
	if len(c.Resources.Limits) != 0 {
		t.Errorf("limits = %v, want none: a memory limit would cap what the reader leaves in the page cache", c.Resources.Limits)
	}
	if _, ok := c.Resources.Requests[corev1.ResourceMemory]; !ok {
		t.Errorf("requests = %v, want a small memory request", c.Resources.Requests)
	}
	if len(c.VolumeMounts) != 1 || !c.VolumeMounts[0].ReadOnly || c.VolumeMounts[0].MountPath != "/model" {
		t.Errorf("volumeMounts = %+v, want /model read-only", c.VolumeMounts)
	}
	if len(s.Volumes) != 1 || s.Volumes[0].HostPath == nil || s.Volumes[0].HostPath.Path != hostDir+"/revisions/hf-on" {
		t.Errorf("volumes = %+v, want hostPath %s/revisions/hf-on", s.Volumes, hostDir)
	}
}

// finish moves a reader to a final phase, as the kubelet would.
func (e *env) finish(p *corev1.Pod, phase corev1.PodPhase, term corev1.ContainerStateTerminated) {
	e.t.Helper()
	p.Status.Phase = phase
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "warm", State: corev1.ContainerState{Terminated: &term}}}
	if err := e.c.Status().Update(e.t.Context(), p); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) reconcile(p *corev1.Pod) {
	e.t.Helper()
	if _, err := e.w.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: p.Name}}); err != nil {
		e.t.Fatal(err)
	}
}

func TestFinishedReaderIsReportedAndDeleted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		phase     corev1.PodPhase
		term      corev1.ContainerStateTerminated
		wantEvent string
	}{
		{"succeeded", corev1.PodSucceeded, corev1.ContainerStateTerminated{Message: `{"bytes":10000000000,"seconds":29.5}`},
			"Normal Warmed Read 10.00 GB of revision hf-on into the page cache in 29.5s"},
		{"failed", corev1.PodFailed, corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", Message: "read /model/x: input/output error"},
			"Warning WarmFailed Revision hf-on: read /model/x: input/output error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.publish("hf-on", 1)
			p := e.readers()[0]

			e.reconcile(&p)
			if len(e.readers()) != 1 || e.notified.Load() != 0 {
				t.Fatalf("a running reader was deleted or reported")
			}

			e.finish(&p, tc.phase, tc.term)
			e.st.resident[rev(t, "hf-on")] = [2]int64{10e9, 10e9}
			e.reconcile(&p)
			if pods := e.readers(); len(pods) != 0 {
				t.Errorf("reader pods = %v, want the finished one deleted", names(pods))
			}
			if e.notified.Load() != 1 {
				t.Errorf("agent notified %d times, want once so it reports residentBytes", e.notified.Load())
			}
			select {
			case ev := <-e.rec.Events:
				if !strings.HasPrefix(ev, tc.wantEvent) {
					t.Errorf("event = %q, want prefix %q", ev, tc.wantEvent)
				}
			default:
				t.Errorf("no event on the NodeCache")
			}

			// A second reconcile of the same reader reports nothing more.
			e.reconcile(&p)
			if len(e.rec.Events) != 0 || e.notified.Load() != 1 {
				t.Errorf("a deleted reader was reported again")
			}
			// Now resident, so the next publish starts no reader.
			e.publish("hf-on", 1)
			if pods := e.readers(); len(pods) != 0 {
				t.Errorf("reader pods after a warm = %v, want none", names(pods))
			}
		})
	}
}

// A reader holds its revision from the publish that starts it until it finishes: while its start still runs, while
// the agent's cache does not show it yet, and before its container mounts the hostPath. The agent removes a revision
// only when Readers has none for it.
func TestReaderHoldsItsRevisionFromThePublish(t *testing.T) {
	e := newEnv(t)
	cache := e.lag()
	e.st.gate = make(chan struct{})
	e.w.OnPublish(t.Context(), rev(t, "hf-on"), csi.PodInfo{Namespace: "team-a", Name: "vllm-a"})
	e.wantReaders("hf-on", 1, "while the start runs")

	close(e.st.gate)
	e.w.starts.Wait()
	pods := e.readers()
	if len(pods) != 1 {
		t.Fatalf("reader pods = %v, want 1", names(pods))
	}
	e.wantReaders("hf-on", 1, "with the reader created and not in the cache yet")

	cache.sync(t)
	e.reconcile(&pods[0])
	e.wantReaders("hf-on", 1, "with the reader in the cache")

	e.finish(&pods[0], corev1.PodFailed, corev1.ContainerStateTerminated{ExitCode: 1})
	cache.sync(t)
	e.wantReaders("hf-on", 0, "with the reader finished")
}

// Readers belong to the node, not to an agent pod: one that a previous agent started is reported and deleted by the
// next one, which lists its node's readers when it starts.
func TestReaderOfAPreviousAgentIsReportedAndDeleted(t *testing.T) {
	e := newEnv(t)
	e.publish("hf-on", 1)
	p := e.readers()[0]
	e.finish(&p, corev1.PodSucceeded, corev1.ContainerStateTerminated{Message: `{"bytes":10000000000,"seconds":29.5}`})

	e.w = e.newWarmer(e.c)
	e.reconcile(&p)
	if pods := e.readers(); len(pods) != 0 {
		t.Errorf("reader pods = %v, want the previous agent's deleted", names(pods))
	}
	if len(e.rec.Events) != 1 || e.notified.Load() != 1 {
		t.Errorf("%d events, notified %d times; want the reader reported once", len(e.rec.Events), e.notified.Load())
	}
}

func TestPodName(t *testing.T) {
	short := PodName(node, rev(t, "hf-3f9a1c7d2e44b0a1"))
	if !strings.HasPrefix(short, "mw-warm-hf-3f9a1c7d2e44b0a1-") || len(short) > 63 {
		t.Errorf("PodName = %q, want mw-warm-<revision>-<node hash>", short)
	}
	if other := PodName("gpu-node-2", rev(t, "hf-3f9a1c7d2e44b0a1")); other == short {
		t.Errorf("two nodes share reader name %q", short)
	}
	long := rev(t, strings.Repeat("a", 63))
	if n := PodName(node, long); len(n) > 63 || n != PodName(node, long) {
		t.Errorf("PodName of a long revision = %q, want a stable name of at most 63 characters", n)
	}
}

func names(pods []corev1.Pod) []string {
	out := make([]string, len(pods))
	for i, p := range pods {
		out[i] = p.Name
	}
	return out
}
