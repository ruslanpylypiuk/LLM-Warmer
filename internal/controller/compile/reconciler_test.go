package compile

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
)

const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// stored is a pod as the API server holds it after the webhook: the engine with its compile cache volume, the key the
// webhook wrote, the gate, and ContainersReady since t0.
func stored(name string, edit ...func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name, UID: uid(name), Labels: map[string]string{v1alpha1.RevisionLabel: rev}},
		Spec: corev1.PodSpec{
			NodeName: node, ServiceAccountName: "default",
			ReadinessGates: []corev1.PodReadinessGate{{ConditionType: v1alpha1.CompileCacheGate}},
			Containers: []corev1.Container{{
				Name: "engine", Image: "vllm/vllm-openai@" + digest,
				VolumeMounts:   []corev1.VolumeMount{{Name: "modelwarm-compile-cache", MountPath: "/var/cache/modelwarm"}},
				ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(8000)}}},
			}},
			Volumes: []corev1.Volume{{Name: "modelwarm-compile-cache", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
				Driver: v1alpha1.CSIDriver, ReadOnly: ptr.To(false),
				VolumeAttributes: map[string]string{v1alpha1.CSIRevisionAttribute: rev, compilekey.Attribute: ""},
			}}}},
		},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(t0)},
		}},
	}
	k, err := compilekey.PodKey(p, "")
	if err != nil {
		panic(err)
	}
	p.Spec.Volumes[0].CSI.VolumeAttributes[compilekey.Attribute] = k.String()
	for _, e := range edit {
		e(p)
	}
	return p
}

type env struct {
	t   *testing.T
	ctx context.Context
	c   client.Client
	r   *Reconciler
	now time.Time
	// writes lists each write in order: "apply" or "record <pod>".
	writes []string
	// applyErr fails the next applies.
	applyErr error
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: context.Background(), now: t0.Add(5 * time.Second)}
	e.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.NodeCache{}, &corev1.Pod{}).
		WithIndex(&corev1.Pod{}, nodeNameField, func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if e.applyErr != nil {
					return e.applyErr
				}
				e.writes = append(e.writes, "apply")
				return c.Apply(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				err := c.SubResource(sub).Patch(ctx, obj, p, opts...)
				if err == nil {
					e.writes = append(e.writes, "record "+obj.GetName())
				}
				return err
			},
		}).Build()
	e.r = &Reconciler{Client: e.c, APIReader: e.c, Timeout: DefaultTimeout, Now: func() time.Time { return e.now }}
	return e
}

func (e *env) reconcile() (ctrl.Result, error) {
	e.t.Helper()
	e.writes = nil
	return e.r.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
}

func (e *env) mustReconcile() ctrl.Result {
	e.t.Helper()
	res, err := e.reconcile()
	if err != nil {
		e.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (e *env) nodeCache() *v1alpha1.NodeCache {
	e.t.Helper()
	var n v1alpha1.NodeCache
	if err := e.c.Get(e.ctx, types.NamespacedName{Name: node}, &n); err != nil {
		e.t.Fatal(err)
	}
	return &n
}

func (e *env) pod(name string) *corev1.Pod {
	e.t.Helper()
	var p corev1.Pod
	if err := e.c.Get(e.ctx, types.NamespacedName{Namespace: "team-a", Name: name}, &p); err != nil {
		e.t.Fatal(err)
	}
	return &p
}

// agentAnswers writes the answer the agent would give each request: a stored tree.
func (e *env) agentAnswers() {
	e.t.Helper()
	n := e.nodeCache()
	for _, r := range n.Spec.Captures {
		a := storedTree(strings.TrimPrefix(string(r.PodUID), "uid-"))
		n.Status.Captures = append(n.Status.Captures, a)
	}
	if err := e.c.Status().Update(e.ctx, n); err != nil {
		e.t.Fatal(err)
	}
}

func TestAGateOpensOnceWithTheAnswer(t *testing.T) {
	e := newEnv(t, nc(), stored("p"))

	res := e.mustReconcile()
	if got := e.nodeCache().Spec.Captures; len(got) != 1 || got[0].PodKey != e.pod("p").Spec.Volumes[0].CSI.VolumeAttributes[compilekey.Attribute] {
		t.Fatalf("requests = %+v, want one with the pod's key", got)
	}
	if _, _, ok := Recorded(e.pod("p")); ok || res.RequeueAfter != 25*time.Second {
		t.Fatalf("recorded %v before an answer, requeue %v; want nothing and 25s", ok, res.RequeueAfter)
	}

	e.agentAnswers()
	e.mustReconcile()
	if want := []string{"apply", "record p"}; strings.Join(e.writes, ",") != strings.Join(want, ",") {
		t.Errorf("writes = %v, want %v: the entry before the result", e.writes, want)
	}
	n := e.nodeCache()
	if len(n.Spec.CompileCaches) != 1 || n.Spec.CompileCaches[0].Name != tree || len(n.Spec.Captures) != 1 {
		t.Errorf("spec = %+v, want the tree listed and the request kept", n.Spec)
	}
	got, msg, ok := Recorded(e.pod("p"))
	if !ok || got != Captured || msg != "listed tree "+tree {
		t.Errorf("recorded %v %q %v, want captured", got, msg, ok)
	}
	if c := e.pod("p").Status.Conditions[1]; c.Reason != "Captured" || !c.LastTransitionTime.Time.Equal(e.now.Truncate(time.Second)) {
		t.Errorf("condition = %+v", c)
	}

	e.mustReconcile()
	if n := e.nodeCache(); len(n.Spec.Captures) != 0 || len(n.Spec.CompileCaches) != 1 {
		t.Errorf("spec = %+v, want the request dropped and the tree kept", n.Spec)
	}
	if strings.Contains(strings.Join(e.writes, ","), "record") {
		t.Errorf("writes = %v, want no second record", e.writes)
	}
	// The placement's field is untouched.
	if n := e.nodeCache(); len(n.Spec.Revisions) != 1 || n.Spec.Revisions[0].CompileNamespaces[0] != "team-a" {
		t.Errorf("revisions = %+v", n.Spec.Revisions)
	}
}

// A pass that plans the lists the node has writes nothing, whether nothing is due yet or all is settled.
func TestAPassThatChangesNothingWritesNothing(t *testing.T) {
	e := newEnv(t, nc(), stored("p", func(p *corev1.Pod) { p.Status.Conditions = nil }))
	e.mustReconcile()
	if len(e.writes) != 0 {
		t.Errorf("writes = %v before ContainersReady, want none", e.writes)
	}

	e = newEnv(t, nc(), stored("p"))
	e.mustReconcile()
	e.agentAnswers()
	e.mustReconcile()
	e.mustReconcile()
	e.mustReconcile()
	if len(e.writes) != 0 {
		t.Errorf("writes = %v on a settled node, want none", e.writes)
	}
}

func TestNoResultBeforeItsEntryIsListed(t *testing.T) {
	e := newEnv(t, nc(asked("p"), answer(storedTree("p"))), stored("p"))
	e.applyErr = errors.New("conflict")
	if _, err := e.reconcile(); err == nil {
		t.Fatal("reconcile succeeded with a failed apply")
	}
	if _, _, ok := Recorded(e.pod("p")); ok {
		t.Error("the result was recorded although its entry was not listed")
	}
	e.applyErr = nil
	e.mustReconcile()
	if r, _, _ := Recorded(e.pod("p")); r != Captured {
		t.Errorf("result %q after the retry, want captured", r)
	}
}

// A result that reports no entry needs no apply, so an apply that keeps failing does not hold its gate past the timeout.
func TestAFailedApplyStillRecordsTimeoutsAndRefusals(t *testing.T) {
	restarted := stored("r", func(p *corev1.Pod) {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "engine", RestartCount: 1}}
	})
	e := newEnv(t, nc(asked("p", "q"), answer(storedTree("p"))), stored("p"), stored("q"), restarted)
	e.now = t0.Add(DefaultTimeout)
	e.applyErr = errors.New("conflict")
	if _, err := e.reconcile(); err == nil {
		t.Fatal("reconcile succeeded with a failed apply")
	}
	if r, _, ok := Recorded(e.pod("p")); ok {
		t.Errorf("p recorded %q before its entry was listed", r)
	}
	if r, _, _ := Recorded(e.pod("q")); r != Timeout {
		t.Errorf("q recorded %q, want timeout", r)
	}
	if r, _, _ := Recorded(e.pod("r")); r != Refused {
		t.Errorf("r recorded %q, want refused", r)
	}
}

func TestAPodThatChangedIsNotRecordedFromAStaleRead(t *testing.T) {
	e := newEnv(t, nc(), stored("p"))
	e.now = t0.Add(time.Hour)
	// Someone else writes the pod between this pass's read and its record, as another replica or the kubelet would.
	e.r.APIReader = racingReader{e.c, func() {
		p := e.pod("p")
		p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: "Other", Status: corev1.ConditionTrue})
		if err := e.c.Status().Update(e.ctx, p); err != nil {
			t.Fatal(err)
		}
	}}
	e.mustReconcile()
	if _, _, ok := Recorded(e.pod("p")); ok {
		t.Error("recorded from a stale read")
	}
	if !podPending.Update(event.UpdateEvent{ObjectOld: stored("p"), ObjectNew: e.pod("p")}) {
		t.Error("the write that made the read stale starts no new pass")
	}
	e.r.APIReader = e.c
	e.mustReconcile()
	if r, _, _ := Recorded(e.pod("p")); r != Timeout {
		t.Errorf("result %q on the next pass, want timeout", r)
	}
}

// racingReader runs after once a list has read.
type racingReader struct {
	client.Reader
	after func()
}

func (r racingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := r.Reader.List(ctx, list, opts...)
	r.after()
	return err
}

func TestANodeWithoutNodeCacheRefusesAndCreatesNone(t *testing.T) {
	e := newEnv(t, stored("p"))
	e.mustReconcile()
	if r, msg, _ := Recorded(e.pod("p")); r != Refused || !strings.HasPrefix(msg, "NotOptedIn") || !strings.HasSuffix(msg, "on node "+node) {
		t.Errorf("recorded %q %q, want refused NotOptedIn on node %s", r, msg, node)
	}
	var n v1alpha1.NodeCache
	if err := e.c.Get(e.ctx, types.NamespacedName{Name: node}, &n); err == nil {
		t.Error("a NodeCache was created")
	}
}

// A pod can be bound to a node before placement lists its namespace there, as on a new node. Its volume mounts once the
// namespace is listed, and the pod is captured.
func TestAPodWaitsForItsNamespaceToBeListed(t *testing.T) {
	notListed := nc(func(n *v1alpha1.NodeCache) { n.Spec.Revisions[0].CompileNamespaces = nil })
	e := newEnv(t, notListed, stored("p", func(p *corev1.Pod) { p.Status.Conditions = nil }))
	e.mustReconcile()
	if r, msg, ok := Recorded(e.pod("p")); ok {
		t.Fatalf("recorded %q %q before ContainersReady, want nothing", r, msg)
	}
	n := e.nodeCache()
	n.Spec.Revisions[0].CompileNamespaces = []string{"team-a"}
	if err := e.c.Update(e.ctx, n); err != nil {
		t.Fatal(err)
	}
	p := e.pod("p")
	p.Status.Conditions = stored("p").Status.Conditions
	if err := e.c.Status().Update(e.ctx, p); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile()
	if got := e.nodeCache().Spec.Captures; len(got) != 1 {
		t.Errorf("requests = %+v, want p's", got)
	}
}

func TestOnlyPodsOnTheNodeWithAVolumeCount(t *testing.T) {
	plain := stored("plain", func(p *corev1.Pod) { p.Spec.Volumes = nil; p.Spec.Containers[0].VolumeMounts = nil })
	elsewhere := stored("elsewhere", func(p *corev1.Pod) { p.Spec.NodeName = "gpu2" })
	e := newEnv(t, nc(), plain, elsewhere)
	e.mustReconcile()
	if n := e.nodeCache(); len(n.Spec.Captures) != 0 {
		t.Errorf("requests = %+v, want none", n.Spec.Captures)
	}
}

func TestView(t *testing.T) {
	cases := []struct {
		name string
		edit func(*corev1.Pod)
		want func(*volumePod)
	}{
		{"as admitted", func(*corev1.Pod) {}, func(*volumePod) {}},
		{"no gate", func(p *corev1.Pod) { p.Spec.ReadinessGates = nil }, ungated},
		{"containers not ready", func(p *corev1.Pod) { p.Status.Conditions[0].Status = corev1.ConditionFalse }, notReady},
		{"recorded", func(p *corev1.Pod) {
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: "Hit"})
		}, recorded},
		{"a gate condition that is False is not a record", func(p *corev1.Pod) {
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionFalse})
		}, func(*volumePod) {}},
		{"an init container restarted", func(p *corev1.Pod) {
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", RestartCount: 1}}
		}, func(v *volumePod) { v.Restarted = "init" }},
		{"an ephemeral container", func(p *corev1.Pod) {
			p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug"}}}
		}, func(v *volumePod) { v.Ephemeral = "debug" }},
		{"a tag", func(p *corev1.Pod) { p.Spec.Containers[0].Image = "vllm/vllm-openai:v0.35.0" }, func(v *volumePod) {
			v.NoCapture = `ImageNotPinned: image "vllm/vllm-openai:v0.35.0" of container engine holds no sha256 digest`
			v.Key = "changed"
		}},
		{"no engine", func(p *corev1.Pod) { p.Spec.Containers[0].Image = "busybox@" + digest }, func(v *volumePod) {
			v.NoCapture = `NoEngine: compilekey: container "engine" runs no engine that ModelWarm knows`
			v.Key = ""
		}},
		{"a hand-written key", func(p *corev1.Pod) { p.Spec.Volumes[0].CSI.VolumeAttributes[compilekey.Attribute] = key2 }, func(v *volumePod) { v.VolumeKey = key2 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := stored("p", c.edit)
			got, ok := view(p)
			if !ok {
				t.Fatal("no view of a pod with the volume")
			}
			want := pod("p", func(v *volumePod) {
				v.VolumeKey = stored("p").Spec.Volumes[0].CSI.VolumeAttributes[compilekey.Attribute]
				v.Key = v.VolumeKey
			}, c.want)
			if want.Key == "changed" {
				k, _ := compilekey.PodKey(p, "")
				want.Key = k.String()
			}
			if got != want {
				t.Errorf("view\n got  %+v\n want %+v", got, want)
			}
		})
	}
	if _, ok := view(stored("p", func(p *corev1.Pod) { p.Spec.Volumes = nil })); ok {
		t.Error("a view of a pod without the volume")
	}
}

func TestPodPending(t *testing.T) {
	open := stored("p", func(p *corev1.Pod) {
		p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: "Hit"})
	})
	unbound := stored("p", func(p *corev1.Pod) { p.Spec.NodeName = "" })
	plain := stored("p", func(p *corev1.Pod) { p.Spec.Volumes = nil })
	cases := []struct {
		name string
		e    any
		want bool
	}{
		{"create, waiting", event.CreateEvent{Object: stored("p")}, true},
		{"create, unbound", event.CreateEvent{Object: unbound}, false},
		{"create, no volume", event.CreateEvent{Object: plain}, false},
		{"update, still waiting", event.UpdateEvent{ObjectOld: stored("p"), ObjectNew: stored("p")}, true},
		{"update that records", event.UpdateEvent{ObjectOld: stored("p"), ObjectNew: open}, true},
		{"update after the record", event.UpdateEvent{ObjectOld: open, ObjectNew: open}, false},
		{"delete", event.DeleteEvent{Object: open}, true},
		{"delete, no volume", event.DeleteEvent{Object: plain}, false},
	}
	for _, c := range cases {
		var got bool
		switch ev := c.e.(type) {
		case event.CreateEvent:
			got = podPending.Create(ev)
		case event.UpdateEvent:
			got = podPending.Update(ev)
		case event.DeleteEvent:
			got = podPending.Delete(ev)
		}
		if got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPodNode(t *testing.T) {
	if got := podNode(context.Background(), stored("p")); len(got) != 1 || got[0].Name != node {
		t.Errorf("a bound pod maps to %v, want %s", got, node)
	}
	if got := podNode(context.Background(), stored("p", func(p *corev1.Pod) { p.Spec.NodeName = "" })); len(got) != 0 {
		t.Errorf("an unbound pod maps to %v, want nothing", got)
	}
}
