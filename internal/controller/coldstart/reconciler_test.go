package coldstart

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/compile"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func at(sec float64) metav1.Time {
	return metav1.NewTime(t0.Add(time.Duration(sec * float64(time.Second))))
}

// The start of vllm-0: scheduled at 2 s, image pulled in 6 s, engine started at 10 s, weights loaded from 60 to 80 s,
// Ready at 100 s.
func vllmPod(edit ...func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "vllm-0", UID: "u1", CreationTimestamp: at(0),
			Annotations: map[string]string{v1alpha1.CacheAnnotation: "qwen"}, Labels: map[string]string{v1alpha1.RevisionLabel: "r1"}},
		Spec: corev1.PodSpec{NodeName: "gpu1", Containers: []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai:v0.35.0"}}},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: at(2)},
				{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: at(100)},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "vllm", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: at(10)}},
			}},
		},
	}
	for _, e := range edit {
		e(p)
	}
	return p
}

const vllmLog = "2026-12-14T10:00:30Z INFO vLLM API server version 0.35.0\n2026-12-14T10:01:20Z INFO Loading weights took 20.00 seconds\n"

// kubernetesPhases is the breakdown of vllmPod without its log.
var kubernetesPhases = map[coldstart.Phase]float64{"scheduling": 2, "image-pull": 6, "init": 0, "pod-setup": 2, "ready-wait": 90}

type env struct {
	t    *testing.T
	c    client.Client
	kube *kubefake.Clientset
	// patchErr fails the next writes of a pod's annotation.
	patchErr error
	// stale is what the informer returns for the pod instead of the current one.
	stale *corev1.Pod
	// log is the engine's log, and logReads the options it was read with.
	log      string
	logErr   error
	logReads []corev1.PodLogOptions
	now      time.Time

	r   *Reconciler
	reg *prometheus.Registry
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
	e := &env{t: t, log: vllmLog, now: at(101).Time}
	e.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if pod, ok := obj.(*corev1.Pod); ok && e.stale != nil {
				e.stale.DeepCopyInto(pod)
				return nil
			}
			err := c.Get(ctx, key, obj, opts...)
			if pod, ok := obj.(*corev1.Pod); ok && err == nil {
				cached, _ := trim(pod.DeepCopy()) // as the informer would
				cached.(*corev1.Pod).DeepCopyInto(pod)
			}
			return err
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return errors.New("the controller may patch pods/status, not pods")
		},
		// The API server takes annotations through pods/status. The fake client drops them, so this patches the pod.
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, _ ...client.SubResourcePatchOption) error {
			if sub != "status" {
				return errors.New("unexpected subresource " + sub)
			}
			if e.patchErr != nil {
				return e.patchErr
			}
			return c.Patch(ctx, obj, p)
		},
	}).Build()
	e.kube = kubefake.NewClientset(&corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "pulled"}, Reason: "Pulled",
		InvolvedObject: corev1.ObjectReference{UID: "u1", FieldPath: "spec.containers{vllm}"},
		Message:        `Successfully pulled image "vllm/vllm-openai:v0.35.0" in 6s (6s including waiting).`,
	})
	e.kube.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		e.logReads = append(e.logReads, *a.(clienttesting.GenericAction).GetValue().(*corev1.PodLogOptions))
		return true, &runtime.Unknown{Raw: []byte(e.log)}, e.logErr
	})
	e.start(true)
	return e
}

// start replaces the controller with a new process, which remembers nothing.
func (e *env) start(readLogs bool) {
	e.reg = prometheus.NewRegistry()
	e.r = New(e.c, e.kube, readLogs, func() time.Time { return e.now }, e.reg)
}

func (e *env) reconcile() error {
	_, err := e.r.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team-a", Name: "vllm-0"}})
	return err
}

func (e *env) mustReconcile() {
	e.t.Helper()
	if err := e.reconcile(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) pod() *corev1.Pod {
	e.t.Helper()
	e.stale = nil
	var p corev1.Pod
	if err := e.c.Get(e.t.Context(), client.ObjectKey{Namespace: "team-a", Name: "vllm-0"}, &p); err != nil {
		e.t.Fatal(err)
	}
	return &p
}

// observed is how many pods each phase of qwen has counted, and "total" the pods as a whole. Nil means no series.
func (e *env) observed() (count map[string]uint64, sum map[string]float64) {
	e.t.Helper()
	mfs, err := e.reg.Gather()
	if err != nil {
		e.t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == "modelwarm_compile_cache_starts_total" {
			continue
		}
		for _, m := range mf.Metric {
			phase := "total"
			if mf.GetName() == "modelwarm_coldstart_phase_seconds" {
				phase = label(m, "phase")
			}
			if label(m, "namespace") != "team-a" || label(m, "cache") != "qwen" {
				e.t.Errorf("%s has series %v", mf.GetName(), m.Label)
			}
			if count == nil {
				count, sum = map[string]uint64{}, map[string]float64{}
			}
			count[phase], sum[phase] = m.Histogram.GetSampleCount(), m.Histogram.GetSampleSum()
		}
	}
	return count, sum
}

func label(m *dto.Metric, name string) string {
	for _, l := range m.Label {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

func (e *env) wantCount(when string, n uint64) {
	e.t.Helper()
	if count, _ := e.observed(); count["total"] != n {
		e.t.Errorf("%s: %d pods counted, want %d", when, count["total"], n)
	}
}

func (e *env) breakdown() breakdown {
	e.t.Helper()
	raw, ok := e.pod().Annotations[v1alpha1.ColdstartAnnotation]
	if !ok {
		e.t.Fatal("the pod has no cold-start annotation")
	}
	var b breakdown
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		e.t.Fatal(err)
	}
	return b
}

func modelCache() *v1alpha1.ModelCache {
	return &v1alpha1.ModelCache{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "qwen"}}
}

func TestReportsAPodOnce(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod())
	e.mustReconcile()

	want := map[coldstart.Phase]float64{"scheduling": 2, "image-pull": 6, "init": 0, "pod-setup": 2,
		"runtime-import": 20, "weight-load": 20, "engine-other": 30, "ready-wait": 20}
	if b := e.breakdown(); b.TotalSeconds != 100 || !maps.Equal(b.PhaseSeconds, want) || len(b.Notes) != 0 {
		t.Errorf("annotation = %+v, want 100 s in %v", b, want)
	}
	count, sum := e.observed()
	if count["total"] != 1 || sum["total"] != 100 {
		t.Errorf("total: %d pods, %v s; want 1 pod, 100 s", count["total"], sum["total"])
	}
	for p, s := range want {
		if count[string(p)] != 1 || sum[string(p)] != s {
			t.Errorf("%s: %d pods, %v s; want 1 pod, %v s", p, count[string(p)], sum[string(p)], s)
		}
	}
	// A download took no time, which is an observation; without it the median would be over the pods that had one.
	if count["model-download"] != 1 || sum["model-download"] != 0 {
		t.Errorf("model-download: %d pods, %v s; want 1 pod, 0 s", count["model-download"], sum["model-download"])
	}
	if len(e.logReads) != 1 || e.logReads[0].Container != "vllm" || e.logReads[0].LimitBytes == nil {
		t.Errorf("log reads %+v, want one bounded read of vllm", e.logReads)
	}

	e.mustReconcile()
	e.wantCount("reconciled again", 1)
	e.start(true)
	e.mustReconcile()
	e.wantCount("after a controller restart", 0)
	if len(e.logReads) != 1 {
		t.Errorf("%d log reads, want none for a reported pod", len(e.logReads)-1)
	}
}

// The Ready condition only has seconds: Ready at 100 s may be up to 100.999 s, and the engine can log its last phase in
// between.
func TestALogLineInReadysSecondCounts(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod())
	e.log = vllmLog + "2026-12-14T10:01:40.200Z INFO init engine (profile, create kv cache, warmup model) took 15.50 seconds\n"
	e.mustReconcile()

	// engine-init ends at Ready, not 0.2 s past it, so that the phases still add up to the total.
	want := map[coldstart.Phase]float64{"scheduling": 2, "image-pull": 6, "init": 0, "pod-setup": 2,
		"runtime-import": 20, "weight-load": 20, "engine-init": 15.3, "engine-other": 34.7, "ready-wait": 0}
	b := e.breakdown()
	if b.TotalSeconds != 100 || !maps.Equal(b.PhaseSeconds, want) {
		t.Errorf("annotation = %+v, want 100 s in %v", b, want)
	}
	if count, sum := e.observed(); count["engine-init"] != 1 || sum["engine-init"] != 15.3 {
		t.Errorf("engine-init: %d pods, %v s; want 1 pod, 15.3 s", count["engine-init"], sum["engine-init"])
	}
}

// The informer can still hold the pod from before the annotation when the next event about it is handled.
func TestStaleCopyIsNotReportedTwice(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod())
	stale := e.pod()
	e.mustReconcile()
	e.stale = stale
	if err := e.reconcile(); err == nil {
		t.Error("a write from a stale copy succeeded")
	}
	e.wantCount("after the stale copy", 1)
}

func TestNothingIsCountedUntilTheAnnotationIsWritten(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod())
	e.patchErr = errors.New("the API server is away")
	if err := e.reconcile(); err == nil {
		t.Error("a failed write was not returned, so it would not be retried")
	}
	e.wantCount("after a failed write", 0)
	e.patchErr = nil
	e.mustReconcile()
	e.wantCount("after the retry", 1)

	gone := newEnv(t, modelCache())
	gone.stale = vllmPod()
	gone.mustReconcile()
	gone.wantCount("a pod deleted before the write", 0)
}

func TestKubernetesPhasesWithoutTheEngineLog(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readLogs bool
		log      string
		logErr   error
		image    string
		reads    int
		note     string
	}{
		{name: "readLogs off", log: vllmLog},
		{name: "log unavailable", readLogs: true, logErr: errors.New("kubelet timeout"), reads: 1, note: "engine log not read"},
		{name: "no markers", readLogs: true, log: "plain text\n", reads: 1, note: "no markers"},
		{name: "unknown engine", readLogs: true, log: vllmLog, image: "lmsysorg/sglang:v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, modelCache(), vllmPod(func(p *corev1.Pod) {
				if tc.image != "" {
					p.Spec.Containers[0].Image = tc.image
				}
			}))
			e.log, e.logErr = tc.log, tc.logErr
			e.start(tc.readLogs)
			e.mustReconcile()
			b := e.breakdown()
			delete(b.PhaseSeconds, coldstart.PhaseEngineOther) // zero when the log has no markers
			if b.TotalSeconds != 100 || !maps.Equal(b.PhaseSeconds, kubernetesPhases) {
				t.Errorf("annotation = %+v, want 100 s in %v", b, kubernetesPhases)
			}
			if notes := strings.Join(b.Notes, "; "); (tc.note == "") != (notes == "") || !strings.Contains(notes, tc.note) {
				t.Errorf("notes %q, want %q", notes, tc.note)
			}
			e.wantCount("reported", 1)
			if count, _ := e.observed(); count["weight-load"] != 0 {
				t.Error("weight-load was counted without the log that tells it")
			}
			if len(e.logReads) != tc.reads {
				t.Errorf("%d log reads, want %d", len(e.logReads), tc.reads)
			}
			e.mustReconcile()
			if len(e.logReads) != tc.reads {
				t.Error("the log was read again")
			}
		})
	}
}

// A vllm image whose log has timestamps but none of vLLM's markers, as after a change of log format: only the time to its
// first line is known, and the phases the markers tell are not 0 s.
func TestALogWithoutMarkersTellsNoEnginePhase(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod())
	e.log = "2026-12-14T10:00:30Z {\"level\":\"info\",\"msg\":\"starting\"}\n2026-12-14T10:01:20Z {\"level\":\"info\",\"msg\":\"weights loaded\"}\n"
	e.mustReconcile()

	b := e.breakdown()
	if notes := strings.Join(b.Notes, "; "); !strings.Contains(notes, "no markers") {
		t.Errorf("notes %q, want no markers", notes)
	}
	count, sum := e.observed()
	if count["runtime-import"] != 1 || sum["runtime-import"] != 20 {
		t.Errorf("runtime-import: %d pods, %v s; want 1 pod, 20 s", count["runtime-import"], sum["runtime-import"])
	}
	for _, p := range []coldstart.Phase{coldstart.PhaseModelDownload, coldstart.PhaseWeightLoad, coldstart.PhaseCompile, coldstart.PhaseEngineInit} {
		if _, ok := b.PhaseSeconds[p]; ok || count[string(p)] != 0 {
			t.Errorf("%s: in the annotation %v, %d pods counted; want neither", p, ok, count[string(p)])
		}
	}
}

// A pod whose timestamps no longer tell how it started gets a reason instead of a number, for good: a readiness probe
// that fails and recovers later must not bring it back.
func TestMisleadingPodsAreSkipped(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		now        metav1.Time
		edit       func(*corev1.Pod)
	}{
		{"the engine restarted", "container vllm restarted", at(101), func(p *corev1.Pod) { p.Status.ContainerStatuses[0].RestartCount = 1 }},
		{"a sidecar restarted", "container proxy restarted", at(101), func(p *corev1.Pod) {
			p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{Name: "proxy", RestartCount: 2})
		}},
		{"Ready long before a controller saw it", "first seen Ready more than 1h0m0s after", at(10 + 3601), func(*corev1.Pod) {}},
		{"readiness came back after days of serving", "first seen Ready more than 1h0m0s after", at(300000), func(p *corev1.Pod) {
			p.Status.Conditions[1].LastTransitionTime = at(299990)
		}},
		{"no start time", "no running state", at(101), func(p *corev1.Pod) { p.Status.ContainerStatuses = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, modelCache(), vllmPod(tc.edit))
			e.now = tc.now.Time
			e.mustReconcile()
			var got map[string]string
			if err := json.Unmarshal([]byte(e.pod().Annotations[v1alpha1.ColdstartAnnotation]), &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || !strings.Contains(got["skipped"], tc.want) {
				t.Errorf("annotation = %v, want only skipped: %q", got, tc.want)
			}
			p := e.pod()
			p.Status.Conditions[1].LastTransitionTime = metav1.NewTime(e.now)
			p.Status.ContainerStatuses = vllmPod().Status.ContainerStatuses
			if err := e.c.Status().Update(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			e.mustReconcile()
			e.wantCount("skipped", 0)
		})
	}
}

func TestOtherPodsAreLeftAlone(t *testing.T) {
	for name, edit := range map[string]func(*corev1.Pod){
		"not Ready yet":       func(p *corev1.Pod) { p.Status.Conditions[1].Status = corev1.ConditionFalse },
		"no cache annotation": func(p *corev1.Pod) { p.Annotations = nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, modelCache(), vllmPod(edit))
			e.mustReconcile()
			if v, ok := e.pod().Annotations[v1alpha1.ColdstartAnnotation]; ok {
				t.Errorf("annotation = %q, want none", v)
			}
			e.wantCount("left alone", 0)
		})
	}
}

func TestSeriesFollowTheCache(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod())
	sync := func() {
		t.Helper()
		if _, err := e.r.syncSeries(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team-a", Name: "qwen"}}); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	count, _ := e.observed()
	if len(count) != len(coldstart.Phases)+1 {
		t.Errorf("series %v, want every phase and the total at zero before the first pod", count)
	}
	e.wantCount("before the first pod", 0)
	e.mustReconcile()
	e.wantCount("first pod", 1)

	if err := e.c.Delete(t.Context(), modelCache()); err != nil {
		t.Fatal(err)
	}
	sync()
	if count, _ := e.observed(); count != nil {
		t.Errorf("a deleted cache left series %v", count)
	}

	// A pod that outlived its cache is still annotated, and leaves no series.
	late := newEnv(t, vllmPod())
	late.mustReconcile()
	late.breakdown()
	if count, _ := late.observed(); count != nil {
		t.Errorf("a pod of a deleted cache left series %v", count)
	}
}

// The cache is deleted, and its series dropped, while a report of one of its pods is between the annotation and the
// histograms.
func TestDeletedCacheStaysGoneDuringAReport(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod())
	key := client.ObjectKey{Namespace: "team-a", Name: "qwen"}
	dropped := make(chan error, 1)
	inner := e.r.client
	e.r.client = interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			err := c.Get(ctx, k, o, opts...)
			if _, ok := o.(*v1alpha1.ModelCache); ok && err == nil {
				if err := inner.Delete(ctx, modelCache()); err != nil {
					t.Error(err)
				}
				go func() {
					_, err := e.r.syncSeries(context.Background(), ctrl.Request{NamespacedName: key})
					dropped <- err
				}()
				time.Sleep(20 * time.Millisecond) // long enough to finish, if nothing holds it back
			}
			return err
		},
	})
	e.mustReconcile()
	if err := <-dropped; err != nil {
		t.Fatal(err)
	}
	if count, _ := e.observed(); count != nil {
		t.Errorf("series %v of a deleted cache", count)
	}
}

// withCompileVolume gives the pod the compile cache volume the webhook adds.
func withCompileVolume(p *corev1.Pod) {
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "modelwarm-compile-cache", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
		Driver: v1alpha1.CSIDriver, VolumeAttributes: map[string]string{v1alpha1.CSIRevisionAttribute: "r1", compilekey.Attribute: "sha256:" + strings.Repeat("1", 64)},
	}}})
}

// compiled records the compile cache result as the compile reconciler does.
func compiled(reason, message string) func(*corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
			Type: v1alpha1.CompileCacheGate, Status: corev1.ConditionTrue, Reason: reason, Message: message, LastTransitionTime: at(99),
		})
	}
}

// compileStarts is what modelwarm_compile_cache_starts_total counts for qwen, by result. Nil means no series.
func (e *env) compileStarts() map[string]float64 {
	e.t.Helper()
	mfs, err := e.reg.Gather()
	if err != nil {
		e.t.Fatal(err)
	}
	var out map[string]float64
	for _, mf := range mfs {
		if mf.GetName() != "modelwarm_compile_cache_starts_total" {
			continue
		}
		for _, m := range mf.Metric {
			if label(m, "namespace") != "team-a" || label(m, "cache") != "qwen" {
				e.t.Errorf("%s has series %v", mf.GetName(), m.Label)
			}
			if out == nil {
				out = map[string]float64{}
			}
			out[label(m, "result")] = m.Counter.GetValue()
		}
	}
	return out
}

func TestTheCompileCacheResultIsReportedWithTheStart(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod(withCompileVolume, compiled("Captured", "listed tree cc-1")))
	e.mustReconcile()
	if b := e.breakdown(); b.TotalSeconds != 100 || b.CompileCache == nil || *b.CompileCache != (compileOutcome{Result: compile.Captured, Message: "listed tree cc-1"}) {
		t.Errorf("annotation = %+v, want the start and the captured result", b)
	}
	if got := e.compileStarts(); len(got) != 1 || got["captured"] != 1 {
		t.Errorf("compile cache starts = %v, want one captured", got)
	}
	e.mustReconcile()
	if got := e.compileStarts(); got["captured"] != 1 {
		t.Errorf("compile cache starts = %v after a second pass, want one", got)
	}
}

// A pod without the gate can be Ready before the compile reconciler records Skipped.
func TestAPodWithTheVolumeWaitsForItsResult(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod(withCompileVolume))
	if due(e.pod()) {
		t.Error("due before the compile cache result, from the pod as the informer holds it")
	}
	e.mustReconcile()
	if v, ok := e.pod().Annotations[v1alpha1.ColdstartAnnotation]; ok {
		t.Fatalf("annotation %q before the compile cache result", v)
	}
	p := e.pod()
	compiled("Skipped", "ImageNotPinned: a tag")(p)
	if err := e.c.Status().Update(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	e.mustReconcile()
	if b := e.breakdown(); b.CompileCache == nil || b.CompileCache.Result != compile.Skipped || b.CompileCache.Message != "ImageNotPinned: a tag" {
		t.Errorf("annotation = %+v, want skipped with its reason", b)
	}
	if got := e.compileStarts(); got["skipped"] != 1 {
		t.Errorf("compile cache starts = %v, want one skipped", got)
	}
}

// Anyone who may write a pod's status can set its condition. Only a result the compile reconciler writes, on a pod
// with the volume, is reported and counted, so a reason written by hand makes no series.
func TestOnlyACompileCacheResultOfAPodWithTheVolumeCounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit []func(*corev1.Pod)
	}{
		{"no volume", []func(*corev1.Pod){compiled("Hit", "by hand")}},
		{"a reason that is no result", []func(*corev1.Pod){withCompileVolume, compiled("Bogus", "by hand")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, modelCache(), vllmPod(tc.edit...))
			e.mustReconcile()
			if b := e.breakdown(); b.TotalSeconds != 100 || b.CompileCache != nil {
				t.Errorf("annotation = %+v, want the start without a compile cache result", b)
			}
			if got := e.compileStarts(); got != nil {
				t.Errorf("compile cache starts = %v, want no series", got)
			}
		})
	}
}

func TestAnUnmeasuredStartStillReportsItsCompileCacheResult(t *testing.T) {
	e := newEnv(t, modelCache(), vllmPod(withCompileVolume, compiled("Refused", "ContainerRestarted: container vllm has restarted"),
		func(p *corev1.Pod) { p.Status.ContainerStatuses[0].RestartCount = 1 }))
	e.mustReconcile()
	var got skipped
	if err := json.Unmarshal([]byte(e.pod().Annotations[v1alpha1.ColdstartAnnotation]), &got); err != nil {
		t.Fatal(err)
	}
	if got.Reason == "" || got.CompileCache == nil || got.CompileCache.Result != compile.Refused {
		t.Errorf("annotation = %+v, want skipped and refused", got)
	}
	if starts := e.compileStarts(); starts["refused"] != 1 {
		t.Errorf("compile cache starts = %v, want one refused", starts)
	}
}

func TestCompileSeriesFollowACacheThatCaptures(t *testing.T) {
	capture := modelCache()
	capture.Spec.CompileCache = v1alpha1.CompileCacheCapture
	e := newEnv(t, capture)
	key := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team-a", Name: "qwen"}}
	if _, err := e.r.syncSeries(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if got := e.compileStarts(); len(got) != len(compile.Results) {
		t.Errorf("series %v, want every result at zero", got)
	}
	if err := e.c.Delete(t.Context(), capture); err != nil {
		t.Fatal(err)
	}
	if _, err := e.r.syncSeries(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if got := e.compileStarts(); got != nil {
		t.Errorf("a deleted cache left series %v", got)
	}

	plain := newEnv(t, modelCache())
	if _, err := plain.r.syncSeries(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if got := plain.compileStarts(); got != nil {
		t.Errorf("a cache that does not capture has series %v", got)
	}
}
