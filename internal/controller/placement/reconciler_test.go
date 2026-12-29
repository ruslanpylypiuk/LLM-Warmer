package placement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

type env struct {
	t   *testing.T
	ctx context.Context
	c   client.Client
	r   *Reconciler
	// mu guards writes and statusApplies, which the reconciler's writes append to at once.
	mu     sync.Mutex
	writes []string
	// write, when set, runs before each write with its name in writes, and fails the write with its error.
	write func(name string) error
	// statusApplies holds each ModelCache status apply body.
	statusApplies [][]byte
	// listed holds each list the reconciler read, with a copy of it as it was read. The reconciler reads the informer
	// cache's own objects, so it must not write to them.
	listed []read
}

type read struct{ got, copy client.ObjectList }

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: context.Background()}
	e.c = fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.ModelCache{}, &v1alpha1.ModelRevision{}, &v1alpha1.NodeCache{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				e.listed = append(e.listed, read{got: list, copy: list.DeepCopyObject().(client.ObjectList)})
				return nil
			},
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if err := e.record("apply "+kindName(e.t, obj), nil); err != nil {
					return err
				}
				return c.Apply(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				if err := e.record(fmt.Sprintf("patch %T %s", obj, obj.GetName()), nil); err != nil {
					return err
				}
				return c.Patch(ctx, obj, p, opts...)
			},
			SubResourceApply: func(ctx context.Context, c client.Client, sub string, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
				b, err := json.Marshal(obj)
				if err != nil {
					return err
				}
				if err := e.record("apply/"+sub+" "+kindName(e.t, obj), b); err != nil {
					return err
				}
				return c.SubResource(sub).Apply(ctx, obj, opts...)
			},
		}).
		Build()
	e.r = &Reconciler{Client: e.c, Source: v1alpha1.SourceMirror, Now: func() time.Time { return t0 }}
	return e
}

func (e *env) record(name string, statusApply []byte) error {
	e.mu.Lock()
	e.writes = append(e.writes, name)
	if statusApply != nil {
		e.statusApplies = append(e.statusApplies, statusApply)
	}
	write := e.write
	e.mu.Unlock()
	if write != nil {
		return write(name)
	}
	return nil
}

// kindName runs on the reconciler's goroutines, so it reports with Errorf.
func kindName(t *testing.T, obj runtime.ApplyConfiguration) string {
	t.Helper()
	var o struct {
		Kind     string                `json:"kind"`
		Metadata struct{ Name string } `json:"metadata"`
	}
	b, err := json.Marshal(obj)
	if err == nil {
		err = json.Unmarshal(b, &o)
	}
	if err != nil {
		t.Error(err)
	}
	return o.Kind + " " + o.Metadata.Name
}

func (e *env) reconcile() {
	e.t.Helper()
	e.writes, e.statusApplies, e.listed = nil, nil, nil
	if _, err := e.r.Reconcile(e.ctx, everything); err != nil {
		e.t.Fatalf("reconcile: %v", err)
	}
	for _, l := range e.listed {
		if !reflect.DeepEqual(l.got, l.copy) {
			e.t.Errorf("the reconciler changed the %T it listed", l.got)
		}
	}
}

func (e *env) node(name string) *corev1.Node {
	e.t.Helper()
	var n corev1.Node
	if err := e.c.Get(e.ctx, types.NamespacedName{Name: name}, &n); err != nil {
		e.t.Fatal(err)
	}
	return &n
}

func (e *env) nodeCache(name string) *v1alpha1.NodeCache {
	e.t.Helper()
	var nc v1alpha1.NodeCache
	if err := e.c.Get(e.ctx, types.NamespacedName{Name: name}, &nc); err != nil {
		e.t.Fatal(err)
	}
	return &nc
}

func (e *env) cache(ns, name string) *v1alpha1.ModelCache {
	e.t.Helper()
	var c v1alpha1.ModelCache
	if err := e.c.Get(e.ctx, types.NamespacedName{Namespace: ns, Name: name}, &c); err != nil {
		e.t.Fatal(err)
	}
	return &c
}

// agentReports sets a NodeCache's status as its agent would.
func (e *env) agentReports(name string, phase v1alpha1.RevisionPhase, revs ...string) {
	e.t.Helper()
	nc := e.nodeCache(name)
	nc.Status = v1alpha1.NodeCacheStatus{}
	for _, r := range revs {
		s := v1alpha1.NodeRevisionStatus{Name: r, Phase: phase}
		if phase == v1alpha1.PhaseReady {
			s.VerifiedAt = &metav1.Time{Time: t0}
		}
		nc.Status.Revisions = append(nc.Status.Revisions, s)
	}
	if err := e.c.Status().Update(e.ctx, nc); err != nil {
		e.t.Fatal(err)
	}
}

func revisionNames(nc *v1alpha1.NodeCache) []string {
	var out []string
	for _, r := range nc.Spec.Revisions {
		out = append(out, r.Name)
	}
	return out
}

func TestReconcilePlacesLabelsUntaintsAndRemoves(t *testing.T) {
	gpuNode := func(name string) *corev1.Node {
		n := node(name, map[string]string{"gpu": "true", "team": "ml"}, "other", WarmingTaint)
		return &n
	}
	cpu := node("cpu", nil)
	c := cache("team-a", "qwen", "r1", 4, gpu)
	rev := revision("r1", gb, "team-a")
	e := newEnv(t, gpuNode("g1"), gpuNode("g2"), &cpu, &c, &rev)

	e.reconcile()
	for _, name := range []string{"g1", "g2"} {
		nc := e.nodeCache(name)
		if got := revisionNames(nc); !slices.Equal(got, []string{"r1"}) {
			t.Errorf("%s revisions = %v, want [r1]", name, got)
		}
		if ns := nc.Spec.Revisions[0].AuthorizedNamespaces; !slices.Equal(ns, []string{"team-a"}) {
			t.Errorf("%s authorizedNamespaces = %v, want [team-a]", name, ns)
		}
		if w := nc.Spec.Revisions[0].Warm; w != v1alpha1.WarmOnMount {
			t.Errorf("%s warm = %q, want OnMount", name, w)
		}
		if r := nc.Spec.Revisions[0]; r.Source != v1alpha1.SourceMirror || r.CredentialsSecret != "" {
			t.Errorf("%s source %q, credentialsSecret %q; want Mirror and none", name, r.Source, r.CredentialsSecret)
		}
		want := []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: name, UID: types.UID("uid-" + name)}}
		if !slices.Equal(nc.OwnerReferences, want) {
			t.Errorf("%s ownerReferences = %+v, want %+v", name, nc.OwnerReferences, want)
		}
		if want := map[string]string{v1alpha1.PlacedAnnotationPrefix + "r1": "2026-12-14T12:00:00Z"}; !maps.Equal(nc.Annotations, want) {
			t.Errorf("%s annotations = %v, want %v", name, nc.Annotations, want)
		}
	}
	var ncs v1alpha1.NodeCacheList
	if err := e.c.List(e.ctx, &ncs); err != nil || len(ncs.Items) != 2 {
		t.Errorf("%d NodeCaches (err %v), want 2: none for the cpu node", len(ncs.Items), err)
	}
	st := e.cache("team-a", "qwen").Status
	if st.Nodes != (v1alpha1.NodeCounts{Desired: 2}) {
		t.Errorf("nodes = %+v, want desired 2", st.Nodes)
	}
	if cond := meta.FindStatusCondition(st.Conditions, ConditionReady); cond == nil || cond.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %+v, want False", cond)
	}
	if taints := e.node("g1").Spec.Taints; len(taints) != 2 {
		t.Errorf("g1 taints = %v, want both kept while warming", taints)
	}

	e.agentReports("g1", v1alpha1.PhaseReady, "r1")
	e.agentReports("g2", v1alpha1.PhaseFetching, "r1")
	e.reconcile()
	g1, g2 := e.node("g1"), e.node("g2")
	if want := map[string]string{"gpu": "true", "team": "ml", LabelPrefix + "r1": LabelValue}; !maps.Equal(g1.Labels, want) {
		t.Errorf("g1 labels = %v, want %v", g1.Labels, want)
	}
	if want := []corev1.Taint{{Key: "other", Effect: corev1.TaintEffectNoSchedule}}; !slices.Equal(g1.Spec.Taints, want) {
		t.Errorf("g1 taints = %v, want only the warming taint removed", g1.Spec.Taints)
	}
	if _, ok := g2.Labels[LabelPrefix+"r1"]; ok || len(g2.Spec.Taints) != 2 {
		t.Errorf("g2, still fetching, has labels %v and taints %v, want no ready label and both taints", g2.Labels, g2.Spec.Taints)
	}
	if st := e.cache("team-a", "qwen").Status.Nodes; st != (v1alpha1.NodeCounts{Desired: 2, Ready: 1, Fetching: 1}) {
		t.Errorf("nodes = %+v, want 2 desired, 1 ready, 1 fetching", st)
	}

	e.agentReports("g2", v1alpha1.PhaseReady, "r1")
	e.reconcile()
	st = e.cache("team-a", "qwen").Status
	if cond := meta.FindStatusCondition(st.Conditions, ConditionReady); st.Nodes.Ready != 2 || cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("status = %+v, want 2 ready and Ready=True", st)
	}

	e.reconcile()
	if len(e.writes) != 0 {
		t.Errorf("a converged cluster got writes %v", e.writes)
	}

	if err := e.c.Delete(e.ctx, &c); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	for _, name := range []string{"g1", "g2"} {
		if nc := e.nodeCache(name); len(nc.Spec.Revisions) != 0 || len(nc.Annotations) != 0 {
			t.Errorf("%s revisions = %v and annotations %v after the cache went, want none", name, revisionNames(nc), nc.Annotations)
		}
		if want := map[string]string{"gpu": "true", "team": "ml"}; !maps.Equal(e.node(name).Labels, want) {
			t.Errorf("%s labels = %v, want only the labels placement does not own", name, e.node(name).Labels)
		}
	}
}

// The API server keeps the modelcache reconciler's status fields only if placement's apply never names them.
func TestStatusApplyNamesOnlyNodesAndReady(t *testing.T) {
	n := node("g1", gpu)
	c := cache("team-a", "qwen", "r1", 4, gpu)
	c.Status.Commit, c.Status.TotalBytes = "abc", gb
	c.Status.Conditions = []metav1.Condition{{Type: "Resolved", Status: metav1.ConditionTrue, Reason: "Resolved", LastTransitionTime: metav1.NewTime(t0)}}
	rev := revision("r1", gb)
	e := newEnv(t, &n, &c, &rev)
	e.reconcile()
	if len(e.statusApplies) != 1 {
		t.Fatalf("%d status applies, want 1", len(e.statusApplies))
	}
	var body struct {
		Status map[string]json.RawMessage `json:"status"`
	}
	if err := json.Unmarshal(e.statusApplies[0], &body); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(body.Status)); !slices.Equal(got, []string{"conditions", "nodes"}) {
		t.Errorf("status fields applied = %v, want [conditions nodes]", got)
	}
	var conds []metav1.Condition
	if err := json.Unmarshal(body.Status["conditions"], &conds); err != nil {
		t.Fatal(err)
	}
	if len(conds) != 1 || conds[0].Type != ConditionReady {
		t.Errorf("conditions applied = %+v, want only Ready", conds)
	}
}

// Server-side apply drops a field its manager stops naming, so readyAt goes into every apply once it is set.
func TestStatusApplyKeepsReadyAt(t *testing.T) {
	at := metav1.NewTime(t0)
	for _, ready := range []metav1.ConditionStatus{metav1.ConditionTrue, metav1.ConditionFalse} {
		obj, err := statusApply(CacheStatus{Namespace: "team-a", Name: "qwen", Ready: metav1.Condition{Type: ConditionReady, Status: ready}, ReadyAt: &at})
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Status v1alpha1.ModelCacheStatus `json:"status"`
		}
		if err := json.Unmarshal(b, &body); err != nil {
			t.Fatal(err)
		}
		if body.Status.ReadyAt == nil || !body.Status.ReadyAt.Equal(&at) {
			t.Errorf("Ready=%s: readyAt applied = %v, want %v", ready, body.Status.ReadyAt, at)
		}
	}
}

// A taint list that changed after Plan read it fails the patch's test, so a taint someone just added is never lost.
func TestUntaintFailsWhenTheTaintsChanged(t *testing.T) {
	n := node("cpu", nil, WarmingTaint)
	e := newEnv(t, &n)
	stale := n.DeepCopy()
	fresh := e.node("cpu")
	fresh.Spec.Taints = append(fresh.Spec.Taints, corev1.Taint{Key: "added", Effect: corev1.TaintEffectNoSchedule})
	if err := e.c.Update(e.ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if err := e.r.untaint(e.ctx, stale.Name, stale.Spec.Taints); err == nil {
		t.Fatal("untaint with a stale taint list succeeded")
	}
	if got := len(e.node("cpu").Spec.Taints); got != 2 {
		t.Errorf("%d taints, want both kept", got)
	}
	e.reconcile()
	if want := []corev1.Taint{{Key: "added", Effect: corev1.TaintEffectNoSchedule}}; !slices.Equal(e.node("cpu").Spec.Taints, want) {
		t.Errorf("taints after a fresh reconcile = %v, want %v", e.node("cpu").Spec.Taints, want)
	}
}

// Without the mirror, the applied NodeCache says Origin and names the revision's token Secret.
func TestReconcileWritesOriginAndCredentials(t *testing.T) {
	n := node("g1", gpu)
	c := cache("team-a", "qwen", "r1", 4, gpu)
	rev := revision("r1", gb, "team-a")
	rev.Status.Mirror, rev.Status.Origin = nil, &v1alpha1.Origin{CredentialsSecret: "mw-cred-r1"}
	e := newEnv(t, &n, &c, &rev)
	e.r.Source = v1alpha1.SourceOrigin
	e.reconcile()
	r := e.nodeCache("g1").Spec.Revisions
	if len(r) != 1 || r[0].Source != v1alpha1.SourceOrigin || r[0].CredentialsSecret != "mw-cred-r1" {
		t.Fatalf("revisions %+v, want r1 from the origin with mw-cred-r1", r)
	}
	e.reconcile()
	if len(e.writes) != 0 {
		t.Errorf("a converged cluster got writes %v", e.writes)
	}
}

// The reconciler leaves DiskReservePercent of each node's store free: 100 GB free of 1000 is inside a 20% reserve.
// A node with no room above the reserve is counted in noRoom, and the field leaves the stored status once room returns.
func TestReconcileLeavesTheDiskReserve(t *testing.T) {
	n := node("g1", gpu)
	c := cache("team-a", "qwen", "r1", 4, gpu)
	rev := revision("r1", 10*gb, "team-a")
	nc := nodeCache("g1", 100*gb)
	e := newEnv(t, &n, &c, &rev, &nc)
	applied := func() map[string]int64 {
		t.Helper()
		var body struct {
			Status struct{ Nodes map[string]int64 } `json:"status"`
		}
		if len(e.statusApplies) != 1 {
			t.Fatalf("%d status applies, want 1", len(e.statusApplies))
		}
		if err := json.Unmarshal(e.statusApplies[0], &body); err != nil {
			t.Fatal(err)
		}
		return body.Status.Nodes
	}
	reason := func() string {
		return meta.FindStatusCondition(e.cache("team-a", "qwen").Status.Conditions, ConditionReady).Reason
	}

	e.r.DiskReservePercent = 20
	e.reconcile()
	if names := revisionNames(e.nodeCache("g1")); len(names) != 0 {
		t.Fatalf("revisions %v inside the reserve, want none", names)
	}
	if got, want := applied(), map[string]int64{"desired": 0, "ready": 0, "fetching": 0, "failed": 0, "noRoom": 1}; !maps.Equal(got, want) {
		t.Errorf("nodes applied = %v, want %v", got, want)
	}
	if st := e.cache("team-a", "qwen").Status.Nodes; st != (v1alpha1.NodeCounts{NoRoom: 1}) || reason() != ReasonNoRoom {
		t.Errorf("nodes = %+v, Ready reason %s; want noRoom 1 and NoRoom", st, reason())
	}

	e.r.DiskReservePercent = 0
	e.reconcile()
	if names := revisionNames(e.nodeCache("g1")); !slices.Equal(names, []string{"r1"}) {
		t.Errorf("revisions %v with no reserve, want r1", names)
	}
	if got, want := applied(), map[string]int64{"desired": 1, "ready": 0, "fetching": 0, "failed": 0}; !maps.Equal(got, want) {
		t.Errorf("nodes applied = %v, want %v, with no noRoom", got, want)
	}
	if st := e.cache("team-a", "qwen").Status.Nodes; st != (v1alpha1.NodeCounts{Desired: 1}) || reason() != ReasonWarming {
		t.Errorf("nodes = %+v, Ready reason %s; want desired 1, no noRoom, and Warming", st, reason())
	}
}

// The reconciler asks to run again when a node's time to report ends, and then counts the node in silent with no
// other event. A second run writes nothing, and the field leaves the stored status once the agent reports.
func TestReconcileReportsASilentNode(t *testing.T) {
	g1, g2 := node("g1", labelled(gpu, "r1")), node("g2", gpu)
	c := cache("team-a", "qwen", "r1", 4, gpu)
	rev := revision("r1", gb, "team-a")
	nc1, nc2 := nodeCache("g1", 100*gb, ready("r1")), written(nodeCache("g2", 100*gb, held{name: "r1"}), t0.Add(-time.Minute))
	e := newEnv(t, &g1, &g2, &c, &rev, &nc1, &nc2)
	now := t0
	e.r.Now = func() time.Time { return now }
	applied := func() map[string]int64 {
		t.Helper()
		var body struct {
			Status struct{ Nodes map[string]int64 } `json:"status"`
		}
		if len(e.statusApplies) != 1 {
			t.Fatalf("%d status applies, want 1", len(e.statusApplies))
		}
		if err := json.Unmarshal(e.statusApplies[0], &body); err != nil {
			t.Fatal(err)
		}
		return body.Status.Nodes
	}

	res, err := e.r.Reconcile(e.ctx, everything)
	if err != nil {
		t.Fatal(err)
	}
	if want := AgentTimeout - time.Minute; res.RequeueAfter != want {
		t.Fatalf("RequeueAfter = %v, want %v, when g2's time to report ends", res.RequeueAfter, want)
	}

	now = now.Add(res.RequeueAfter)
	e.reconcile()
	if got, want := applied(), map[string]int64{"desired": 1, "ready": 1, "fetching": 0, "failed": 0, "silent": 1}; !maps.Equal(got, want) {
		t.Errorf("nodes applied = %v, want %v", got, want)
	}
	st := e.cache("team-a", "qwen").Status
	ready := meta.FindStatusCondition(st.Conditions, ConditionReady)
	if st.Nodes != (v1alpha1.NodeCounts{Desired: 1, Ready: 1, Silent: 1}) || ready.Status != metav1.ConditionTrue || !strings.HasSuffix(ready.Message, oneSilent) {
		t.Errorf("nodes %+v, Ready %s %q; want silent 1, and True with a message that names it", st.Nodes, ready.Status, ready.Message)
	}
	e.reconcile()
	if len(e.writes) != 0 {
		t.Errorf("the same cluster again got writes %v", e.writes)
	}

	e.agentReports("g2", v1alpha1.PhaseFetching, "r1")
	e.reconcile()
	if got, want := applied(), map[string]int64{"desired": 2, "ready": 1, "fetching": 1, "failed": 0}; !maps.Equal(got, want) {
		t.Errorf("nodes applied = %v, want %v, with no silent", got, want)
	}
	if st := e.cache("team-a", "qwen").Status.Nodes; st != (v1alpha1.NodeCounts{Desired: 2, Ready: 1, Fetching: 1}) {
		t.Errorf("nodes = %+v once g2 reports, want desired 2 and no silent", st)
	}
}

func TestNodeChangedSkipsHeartbeats(t *testing.T) {
	old := node("a", gpu)
	old.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(t0)
	for _, tc := range []struct {
		name   string
		change func(*corev1.Node)
		want   bool
	}{
		{"heartbeat", func(n *corev1.Node) { n.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(t0.Add(time.Minute)) }, false},
		{"kubelet not Ready", func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionUnknown }, true},
		{"cordoned", func(n *corev1.Node) { n.Spec.Unschedulable = true }, true},
		{"labels", func(n *corev1.Node) { n.Labels["pool"] = "b" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := old.DeepCopy()
			tc.change(n)
			if got := nodeChanged.Update(event.UpdateEvent{ObjectOld: &old, ObjectNew: n}); got != tc.want {
				t.Errorf("Update = %v, want %v", got, tc.want)
			}
		})
	}
}

// Placement applies compileNamespaces with the rest of the node's revisions, and the CompileCache condition with
// Ready. An opt-out takes both away.
func TestReconcileAppliesCompileNamespacesAndCondition(t *testing.T) {
	n := node("g1", gpu)
	a := cache("team-a", "qwen", "r1", 4, gpu)
	a.Spec.CompileCache = v1alpha1.CompileCacheCapture
	b := cache("team-b", "qwen", "r1", 4, gpu)
	rev := revision("r1", gb, "team-a", "team-b")
	e := newEnv(t, &n, &a, &b, &rev)
	e.reconcile()
	if r := e.nodeCache("g1").Spec.Revisions; len(r) != 1 || !slices.Equal(r[0].CompileNamespaces, []string{"team-a"}) {
		t.Fatalf("revisions %+v, want r1 with compileNamespaces [team-a]", r)
	}
	if c := meta.FindStatusCondition(e.cache("team-a", "qwen").Status.Conditions, ConditionCompileCache); c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonEnabled {
		t.Errorf("team-a CompileCache = %+v, want True/%s", c, ReasonEnabled)
	}
	if c := meta.FindStatusCondition(e.cache("team-b", "qwen").Status.Conditions, ConditionCompileCache); c != nil {
		t.Errorf("team-b, which did not opt in, has CompileCache %+v", c)
	}
	e.reconcile()
	if len(e.writes) != 0 {
		t.Errorf("a converged cluster got writes %v", e.writes)
	}

	optedOut := e.cache("team-a", "qwen")
	optedOut.Spec.CompileCache = v1alpha1.CompileCacheNone
	if err := e.c.Update(e.ctx, optedOut); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	if r := e.nodeCache("g1").Spec.Revisions; len(r) != 1 || r[0].CompileNamespaces != nil {
		t.Errorf("after the opt-out, revisions %+v, want r1 without compileNamespaces", r)
	}
	if c := meta.FindStatusCondition(e.cache("team-a", "qwen").Status.Conditions, ConditionCompileCache); c != nil {
		t.Errorf("after the opt-out, team-a has CompileCache %+v", c)
	}
}

// With image warming on, placement applies each node's images with its revisions, and the Images condition with
// Ready. Turned off, both images and rows go, and the condition says Disabled.
func TestReconcileAppliesImagesAndCondition(t *testing.T) {
	n := node("g1", gpu)
	c := withImages(cache("team-a", "qwen", "r1", 4, gpu), t0, image(1))
	rev := revision("r1", gb)
	e := newEnv(t, &n, &c, &rev)
	e.r.ImageWarm = true
	e.reconcile()
	got := e.nodeCache("g1").Spec.Images
	if len(got) != 1 || got[0].Ref != image(1) || !got[0].PlacedAt.Equal(&metav1.Time{Time: t0}) {
		t.Fatalf("images %+v, want %s placed at %v", got, image(1), t0)
	}
	if c := meta.FindStatusCondition(e.cache("team-a", "qwen").Status.Conditions, ConditionImages); c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonEnabled {
		t.Errorf("Images = %+v, want True/%s", c, ReasonEnabled)
	}

	e.r.ImageWarm = false
	e.reconcile()
	if got := e.nodeCache("g1").Spec.Images; len(got) != 0 {
		t.Errorf("with image warming off, images %+v, want none", got)
	}
	if r := revisionNames(e.nodeCache("g1")); !slices.Equal(r, []string{"r1"}) {
		t.Errorf("with image warming off, revisions %v, want r1 kept", r)
	}
	if c := meta.FindStatusCondition(e.cache("team-a", "qwen").Status.Conditions, ConditionImages); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonDisabled {
		t.Errorf("with image warming off, Images = %+v, want False/%s", c, ReasonDisabled)
	}
}

// With image warming off, a NodeCache is applied as it was before images existed: with no images field at all.
func TestNodeCacheApplyLeavesImagesOutWhenNone(t *testing.T) {
	b, err := json.Marshal(nodeCacheApply(NodeCacheSpec{Node: "g1", NodeUID: "uid-g1", Revisions: []v1alpha1.NodeRevision{{Name: "r1", Warm: v1alpha1.WarmOnMount, Source: v1alpha1.SourceMirror}}}))
	if err != nil {
		t.Fatal(err)
	}
	var o struct {
		Spec map[string]json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(o.Spec)), []string{"revisions"}) {
		t.Errorf("applied spec %s, want revisions alone", b)
	}
}

// Placement keeps Writes writes in flight and no more. Each node's labels still go before its NodeCache, and every
// node's writes before any status.
func TestReconcileWritesInParallel(t *testing.T) {
	const limit, nodes = 4, 12
	c := cache("team-a", "qwen", "r1", nodes, gpu)
	rev := revision("r1", gb, "team-a")
	objs := []client.Object{&c, &rev}
	for i := range nodes {
		// A stale ready label to remove, and r1 to place.
		n := node(fmt.Sprintf("g%02d", i), labelled(gpu, "r0"))
		objs = append(objs, &n)
	}
	e := newEnv(t, objs...)
	e.r.Writes = limit
	var mu sync.Mutex
	inflight, most := 0, 0
	full := make(chan struct{})
	// The writes in flight can fall below the limit and reach it again.
	reached := sync.OnceFunc(func() { close(full) })
	e.write = func(string) error {
		mu.Lock()
		inflight++
		most = max(most, inflight)
		if inflight == limit {
			reached()
		}
		mu.Unlock()
		// Waits until limit writes are in flight. One at a time, each would wait the whole timeout.
		select {
		case <-full:
		case <-time.After(2 * time.Second):
		}
		mu.Lock()
		inflight--
		mu.Unlock()
		return nil
	}
	e.reconcile()
	if most != limit {
		t.Errorf("at most %d writes in flight, want %d", most, limit)
	}
	at := func(w string) int { return slices.Index(e.writes, w) }
	firstStatus := slices.IndexFunc(e.writes, func(w string) bool { return strings.HasPrefix(w, "apply/status ") })
	if firstStatus < 0 {
		t.Fatalf("writes %v, want a status", e.writes)
	}
	for i := range nodes {
		label, spec := at(fmt.Sprintf("apply Node g%02d", i)), at(fmt.Sprintf("apply NodeCache g%02d", i))
		if label < 0 || spec < label || spec > firstStatus {
			t.Errorf("g%02d: labels at %d, NodeCache at %d, first status at %d of %v; want them in that order", i, label, spec, firstStatus, e.writes)
		}
	}
}

// A node whose labels fail keeps its NodeCache while that would drop a revision the node still advertises. A node
// whose spec only adds a revision still gets it.
func TestReconcileHoldsTheSpecOfANodeWhoseLabelsFail(t *testing.T) {
	poolA, poolB := map[string]string{"pool": "a"}, map[string]string{"pool": "b"}
	a, b := node("a", poolA), node("b", poolB)
	onA, onB := cache("team-a", "qwen-a", "r1", 4, poolA), cache("team-a", "qwen-b", "r1", 4, poolB)
	r1, r2 := revision("r1", gb, "team-a"), revision("r2", gb, "team-a")
	e := newEnv(t, &a, &b, &onA, &onB, &r1, &r2)
	e.reconcile()
	e.agentReports("a", v1alpha1.PhaseReady, "r1")
	e.reconcile()
	// a advertises r1. b holds it Ready too, before its label.
	e.agentReports("b", v1alpha1.PhaseReady, "r1")
	if err := e.c.Delete(e.ctx, &onA); err != nil {
		t.Fatal(err)
	}
	llama := cache("team-a", "llama", "r2", 4, poolB)
	if err := e.c.Create(e.ctx, &llama); err != nil {
		t.Fatal(err)
	}

	refused := errors.New("refused")
	e.writes, e.write = nil, func(w string) error {
		if strings.HasPrefix(w, "apply Node ") {
			return refused
		}
		return nil
	}
	if _, err := e.r.Reconcile(e.ctx, everything); !errors.Is(err, refused) {
		t.Fatalf("reconcile: %v, want the label errors", err)
	}
	if got := revisionNames(e.nodeCache("a")); slices.Contains(e.writes, "apply NodeCache a") || !slices.Equal(got, []string{"r1"}) {
		t.Errorf("a's NodeCache lists %v after writes %v, want r1 kept while a advertises it", got, e.writes)
	}
	if got := revisionNames(e.nodeCache("b")); !slices.Equal(got, []string{"r1", "r2"}) {
		t.Errorf("b's NodeCache lists %v, want r2 added though its labels failed", got)
	}

	e.write = nil
	e.reconcile()
	if l, revs := e.node("a").Labels, revisionNames(e.nodeCache("a")); !maps.Equal(l, poolA) || len(revs) != 0 {
		t.Errorf("once the labels go through, a has labels %v and revisions %v, want neither r1", l, revs)
	}
}

// A reconcile whose context ends starts no more writes and returns the context's error, not one error a write.
func TestReconcileStopsWritingWhenCancelled(t *testing.T) {
	c := cache("team-a", "qwen", "r1", 50, gpu)
	rev := revision("r1", gb, "team-a")
	objs := []client.Object{&c, &rev}
	for i := range 50 {
		n := node(fmt.Sprintf("g%02d", i), gpu)
		objs = append(objs, &n)
	}
	e := newEnv(t, objs...)
	e.r.Writes = 1
	ctx, cancel := context.WithCancel(e.ctx)
	e.write = func(string) error {
		cancel()
		return nil
	}
	if _, err := e.r.Reconcile(ctx, everything); !errors.Is(err, context.Canceled) {
		t.Fatalf("reconcile: %v, want %v", err, context.Canceled)
	}
	if len(e.writes) != 1 {
		t.Errorf("writes %v after the cancel, want only the one in flight", e.writes)
	}
}

// An API server that refuses every write gets one error that names a few and counts the rest.
func TestReconcileErrorCountsWhatItDoesNotList(t *testing.T) {
	c := cache("team-a", "qwen", "r1", 20, gpu)
	rev := revision("r1", gb, "team-a")
	objs := []client.Object{&c, &rev}
	for i := range 20 {
		n := node(fmt.Sprintf("g%02d", i), gpu)
		objs = append(objs, &n)
	}
	e := newEnv(t, objs...)
	e.write = func(w string) error { return fmt.Errorf("refused %s", w) }
	_, err := e.r.Reconcile(e.ctx, everything)
	// 20 NodeCaches and 1 status.
	if err == nil || strings.Count(err.Error(), "refused") != errorsShown || !strings.Contains(err.Error(), fmt.Sprintf("and %d more errors", 21-errorsShown)) {
		t.Errorf("reconcile: %v, want %d errors listed and the other %d counted", err, errorsShown, 21-errorsShown)
	}
}
