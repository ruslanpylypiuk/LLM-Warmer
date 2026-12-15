package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

const (
	revA = "hf-aaaaaaaaaaaaaaaa"
	revB = "hf-bbbbbbbbbbbbbbbb"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func modelCache(ns, name, rev string) *v1alpha1.ModelCache {
	return &v1alpha1.ModelCache{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       v1alpha1.ModelCacheSpec{Placement: v1alpha1.Placement{NodeSelector: map[string]string{"gpu": "true"}}},
		Status:     v1alpha1.ModelCacheStatus{ResolvedRevision: rev},
	}
}

func revision(name string, namespaces ...string) *v1alpha1.ModelRevision {
	return &v1alpha1.ModelRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     v1alpha1.ModelRevisionStatus{AuthorizedNamespaces: namespaces},
	}
}

func cluster(t *testing.T) client.Reader {
	unresolved := modelCache("team-a", "unresolved", "")
	unresolved.Status.Conditions = []metav1.Condition{{Type: "Resolved", Status: metav1.ConditionFalse, Reason: "Unauthorized", Message: "the repo is gated"}}
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		modelCache("team-a", "qwen", revA), modelCache("team-a", "fresh", ""), unresolved, modelCache("team-a", "revoked", revB),
		modelCache("team-b", "theirs", revB), revision(revA, "team-a"), revision(revB, "team-b"),
	).Build()
}

// admit sends raw through the handler the API server calls, and returns the pod after its patch.
func admit(t *testing.T, r client.Reader, ns string, raw []byte) (admission.Response, *corev1.Pod) {
	t.Helper()
	return admitBy(t, NewPods(r, prometheus.NewRegistry()), ns, raw)
}

func admitBy(t *testing.T, p *Pods, ns string, raw []byte) (admission.Response, *corev1.Pod) {
	t.Helper()
	h := admission.WithDefaulter(testScheme(t), p)
	resp := h.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create, Namespace: ns, Object: runtime.RawExtension{Raw: raw},
	}})
	if !resp.Allowed {
		return resp, nil
	}
	out := raw
	if resp.Patch != nil {
		p, err := jsonpatch.DecodePatch(resp.Patch)
		if err != nil {
			t.Fatal(err)
		}
		if out, err = p.Apply(raw); err != nil {
			t.Fatal(err)
		}
	}
	var pod corev1.Pod
	if err := json.Unmarshal(out, &pod); err != nil {
		t.Fatal(err)
	}
	return resp, &pod
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func annotated(annotations map[string]string, edit ...func(*corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "vllm-", Annotations: annotations},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm", Image: "vllm"}}},
	}
	for _, e := range edit {
		e(p)
	}
	return p
}

func modelVolume(name, rev string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
		Driver: "modelwarm.io", ReadOnly: ptr.To(true), VolumeAttributes: map[string]string{"revision": rev},
	}}}
}

func TestAnnotatedPodGetsTheModel(t *testing.T) {
	_, got := admit(t, cluster(t), "team-a", mustJSON(t, annotated(map[string]string{"modelwarm.io/cache": "qwen"})))
	if got == nil {
		t.Fatal("denied")
	}
	want := annotated(map[string]string{"modelwarm.io/cache": "qwen"})
	want.Labels = map[string]string{"modelwarm.io/revision": revA}
	want.Spec.NodeSelector = map[string]string{"gpu": "true"}
	want.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 100, Preference: corev1.NodeSelectorTerm{
			MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "rev.modelwarm.io/" + revA, Operator: "In", Values: []string{"ready"}}},
		}}},
	}}
	want.Spec.Volumes = []corev1.Volume{modelVolume("modelwarm-model", revA)}
	want.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODELWARM_MODEL_PATH", Value: "/models/qwen"}, {Name: "HF_HUB_OFFLINE", Value: "1"}}
	want.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "modelwarm-model", MountPath: "/models/qwen", ReadOnly: true}}
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("got  %s\nwant %s", mustJSON(t, got), mustJSON(t, want))
	}
}

func TestKeepsWhatThePodHas(t *testing.T) {
	zone := corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: "In", Values: []string{"a"}}}}
	in := annotated(map[string]string{"modelwarm.io/cache": "qwen", "modelwarm.io/mount-path": "/weights/"}, func(p *corev1.Pod) {
		p.Labels = map[string]string{"app": "vllm"}
		p.Spec.NodeSelector = map[string]string{"gpu": "true", "disk": "nvme"}
		p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution:  &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{zone}},
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 5, Preference: zone}},
		}}
		p.Spec.Volumes = []corev1.Volume{{Name: "shm"}}
		p.Spec.InitContainers = []corev1.Container{{Name: "proxy", Image: "proxy"}}
		p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "HF_HUB_OFFLINE", Value: "0"}, {Name: "X", Value: "$(MODELWARM_MODEL_PATH)/x"}}
		p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "shm", MountPath: "/dev/shm"}}
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "side", Image: "side"})
	})
	_, got := admit(t, cluster(t), "team-a", mustJSON(t, in))
	if got == nil {
		t.Fatal("denied")
	}
	if got.Labels["app"] != "vllm" || got.Spec.NodeSelector["disk"] != "nvme" || len(got.Spec.Volumes) != 2 {
		t.Errorf("lost a label, selector or volume: %s", mustJSON(t, got))
	}
	na := got.Spec.Affinity.NodeAffinity
	if !equality.Semantic.DeepEqual(na.RequiredDuringSchedulingIgnoredDuringExecution, in.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution) ||
		len(na.PreferredDuringSchedulingIgnoredDuringExecution) != 2 {
		t.Errorf("affinity: %s", mustJSON(t, na))
	}
	if !equality.Semantic.DeepEqual(got.Spec.InitContainers, in.Spec.InitContainers) {
		t.Errorf("init containers changed: %s", mustJSON(t, got.Spec.InitContainers))
	}
	wantEnv := []corev1.EnvVar{{Name: "MODELWARM_MODEL_PATH", Value: "/weights"}, {Name: "HF_HUB_OFFLINE", Value: "0"}, {Name: "X", Value: "$(MODELWARM_MODEL_PATH)/x"}}
	if !slices.Equal(got.Spec.Containers[0].Env, wantEnv) {
		t.Errorf("env = %v, want %v", got.Spec.Containers[0].Env, wantEnv)
	}
	for _, c := range got.Spec.Containers {
		if !slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "modelwarm-model" && m.MountPath == "/weights" }) {
			t.Errorf("container %s has no model mount", c.Name)
		}
	}
}

// A pod copied from a running one carries what the webhook wrote for the revision of that time.
func TestAdmittingAnAdmittedPod(t *testing.T) {
	_, first := admit(t, cluster(t), "team-a", mustJSON(t, annotated(map[string]string{"modelwarm.io/cache": "qwen"})))
	_, again := admit(t, cluster(t), "team-a", mustJSON(t, first))
	if !equality.Semantic.DeepEqual(first, again) {
		t.Errorf("second admission changed the pod:\n%s\n%s", mustJSON(t, first), mustJSON(t, again))
	}
	measured := first.DeepCopy()
	measured.Annotations["modelwarm.io/coldstart"] = `{"totalSeconds":104}`
	if _, again = admit(t, cluster(t), "team-a", mustJSON(t, measured)); !equality.Semantic.DeepEqual(first, again) {
		t.Errorf("the copy keeps the cold start of the pod it was copied from: %v", again.Annotations)
	}

	moved := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(modelCache("team-a", "qwen", revB), revision(revB, "team-a")).Build()
	_, again = admit(t, moved, "team-a", mustJSON(t, first))
	if again == nil || len(again.Spec.Volumes) != 1 || again.Spec.Volumes[0].CSI.VolumeAttributes["revision"] != revB || again.Labels["modelwarm.io/revision"] != revB {
		t.Errorf("the pod did not move to the cache's new revision: %s", mustJSON(t, again))
	}
}

func TestDenied(t *testing.T) {
	cache := func(name string) map[string]string { return map[string]string{"modelwarm.io/cache": name} }
	at := func(p string) map[string]string {
		return map[string]string{"modelwarm.io/cache": "qwen", "modelwarm.io/mount-path": p}
	}
	volume := func(v corev1.Volume) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.Spec.Volumes = append(p.Spec.Volumes, v) }
	}
	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{"empty annotation", annotated(cache("")), "is empty"},
		{"unknown cache", annotated(cache("nope")), `namespace team-a has no ModelCache "nope"`},
		{"another namespace's cache", annotated(cache("theirs")), `has no ModelCache "theirs"`},
		{"cache not looked at yet", annotated(cache("fresh")), "no resolved revision yet (it was just created)"},
		{"cache that cannot resolve", annotated(cache("unresolved")), "Unauthorized: the repo is gated"},
		{"namespace lost access", annotated(cache("revoked")), "may not use model revision"},
		{"relative mount path", annotated(at("models")), "is not an absolute path below /"},
		{"root mount path", annotated(at("/a/..")), "is not an absolute path below /"},
		{"empty mount path", annotated(at("")), "is not an absolute path below /"},
		{"mount path in use", annotated(cache("qwen"), func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "x", MountPath: "/models/qwen/"}}
		}), "container vllm already mounts volume x at /models/qwen"},
		{"volume name in use", annotated(cache("qwen"), volume(corev1.Volume{Name: "modelwarm-model"})), "already has a volume named modelwarm-model"},
		{"selector that excludes the cache's nodes", annotated(cache("qwen"), func(p *corev1.Pod) {
			p.Spec.NodeSelector = map[string]string{"gpu": "false"}
		}), "has gpu=false, but ModelCache qwen is placed on nodes with gpu=true"},
		{"hand-written volume of another namespace's revision", annotated(nil, volume(modelVolume("m", revB))), "may not use model revision"},
		{"hand-written volume of no revision", annotated(nil, volume(modelVolume("m", "hf-0000000000000000"))), "may not use model revision"},
		{"hand-written volume without a revision", annotated(nil, volume(modelVolume("m", ""))), "may not use model revision"},
		{"annotated, with another namespace's volume", annotated(cache("qwen"), volume(modelVolume("m", revB))), "volume m: namespace team-a may not use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := admit(t, cluster(t), "team-a", mustJSON(t, tc.pod))
			if resp.Allowed {
				t.Fatal("allowed")
			}
			if resp.Result.Code != http.StatusForbidden || !strings.Contains(resp.Result.Message, tc.want) {
				t.Errorf("%d %q, want 403 with %q", resp.Result.Code, resp.Result.Message, tc.want)
			}
		})
	}
}

func TestHandWrittenVolumeIsLeftAlone(t *testing.T) {
	in := annotated(nil, func(p *corev1.Pod) { p.Spec.Volumes = []corev1.Volume{modelVolume("m", revA)} })
	resp, _ := admit(t, cluster(t), "team-a", mustJSON(t, in))
	if !resp.Allowed || len(resp.Patches) != 0 || resp.Patch != nil {
		t.Errorf("allowed=%v patches=%v", resp.Allowed, resp.Patches)
	}
}

// The API server may be newer than the types this was built with.
func TestKeepsFieldsItDoesNotKnow(t *testing.T) {
	raw := []byte(`{"metadata":{"annotations":{"modelwarm.io/cache":"qwen"}},"spec":{"fromTheFuture":{"a":1},"containers":[{"name":"c","image":"i","alsoNew":true}]}}`)
	resp, pod := admit(t, cluster(t), "team-a", raw)
	if pod == nil || len(pod.Spec.Volumes) != 1 {
		t.Fatalf("not mutated: %+v", resp)
	}
	for _, p := range resp.Patches {
		if p.Operation == "remove" {
			t.Errorf("removes %s", p.Path)
		}
	}
}

func TestLookupFailureIsNotADenial(t *testing.T) {
	broken := fake.NewClientBuilder().WithScheme(testScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return context.DeadlineExceeded
		},
	}).Build()
	for name, pod := range map[string]*corev1.Pod{
		"cache":    annotated(map[string]string{"modelwarm.io/cache": "qwen"}),
		"revision": annotated(nil, func(p *corev1.Pod) { p.Spec.Volumes = []corev1.Volume{modelVolume("m", revA)} }),
	} {
		resp, _ := admit(t, broken, "team-a", mustJSON(t, pod))
		if resp.Allowed || resp.Result.Code != http.StatusInternalServerError {
			t.Errorf("%s: allowed=%v code=%d, want a 500", name, resp.Allowed, resp.Result.Code)
		}
	}
}

func TestRequestsAreCountedByResult(t *testing.T) {
	reader := interceptor.NewClient(cluster(t).(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == "broken" {
				return context.DeadlineExceeded
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	p := NewPods(reader, prometheus.NewRegistry())
	for _, cache := range []string{"qwen", "nope", "theirs", "broken"} {
		admitBy(t, p, "team-a", mustJSON(t, annotated(map[string]string{"modelwarm.io/cache": cache})))
	}
	for result, want := range map[string]float64{"allowed": 1, "denied": 2, "error": 1} {
		if got := testutil.ToFloat64(p.requests.WithLabelValues(result)); got != want {
			t.Errorf("%s = %v, want %v", result, got, want)
		}
	}
}
