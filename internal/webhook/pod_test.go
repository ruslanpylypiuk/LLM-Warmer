package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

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
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
)

const (
	revA = "hf-aaaaaaaaaaaaaaaa"
	revB = "hf-bbbbbbbbbbbbbbbb"
	revC = "hf-cccccccccccccccc"
	revD = "hf-dddddddddddddddd"
	revE = "hf-eeeeeeeeeeeeeeee"
	revF = "hf-ffffffffffffffff"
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

// optedIn is a cache whose namespace opted in to the compile cache, and that placement listed in the revision's
// compile namespaces.
func optedIn(ns, name, rev string) *v1alpha1.ModelCache {
	c := askedFor(ns, name, rev)
	c.Status.Conditions = []metav1.Condition{{Type: "CompileCache", Status: metav1.ConditionTrue, Reason: "Enabled"}}
	return c
}

// askedFor is a cache that asks for the compile cache, before placement has written its CompileCache condition.
func askedFor(ns, name, rev string) *v1alpha1.ModelCache {
	c := modelCache(ns, name, rev)
	c.Spec.CompileCache = v1alpha1.CompileCacheCapture
	return c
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
	// Eight other namespaces keep compile caches of revD.
	crowded := askedFor("team-a", "crowded", revD)
	crowded.Status.Conditions = []metav1.Condition{{Type: "CompileCache", Status: metav1.ConditionFalse, Reason: "TooManyNamespaces"}}
	leaving := optedIn("team-a", "leaving", revF)
	leaving.DeletionTimestamp, leaving.Finalizers = &metav1.Time{Time: time.Now()}, []string{"example.com/hold"}
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		modelCache("team-a", "qwen", revA), modelCache("team-a", "fresh", ""), unresolved, modelCache("team-a", "revoked", revB),
		modelCache("team-b", "theirs", revB), optedIn("team-a", "qwen-cc", revC),
		crowded, askedFor("team-a", "unplaced", revE), leaving,
		revision(revA, "team-a"), revision(revB, "team-b"), revision(revC, "team-a"),
		revision(revD, "team-a"), revision(revE, "team-a"), revision(revF, "team-a"),
	).Build()
}

// admit sends raw through the handler the API server calls, with the compile cache on, and returns the pod after its
// patch.
func admit(t *testing.T, r client.Reader, ns string, raw []byte) (admission.Response, *corev1.Pod) {
	t.Helper()
	return admitBy(t, NewPods(r, prometheus.NewRegistry(), true), ns, raw)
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

// withModel is what the webhook makes of a pod annotated with cache, resolved to rev, when it adds no compile cache.
func withModel(cache, rev string) *corev1.Pod {
	want := annotated(map[string]string{"modelwarm.io/cache": cache})
	want.Labels = map[string]string{"modelwarm.io/revision": rev}
	want.Spec.NodeSelector = map[string]string{"gpu": "true"}
	want.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 100, Preference: corev1.NodeSelectorTerm{
			MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "rev.modelwarm.io/" + rev, Operator: "In", Values: []string{"ready"}}},
		}}},
	}}
	want.Spec.Volumes = []corev1.Volume{modelVolume("modelwarm-model", rev)}
	want.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODELWARM_MODEL_PATH", Value: "/models/" + cache}, {Name: "HF_HUB_OFFLINE", Value: "1"}}
	want.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "modelwarm-model", MountPath: "/models/" + cache, ReadOnly: true}}
	return want
}

func TestAnnotatedPodGetsTheModel(t *testing.T) {
	_, got := admit(t, cluster(t), "team-a", mustJSON(t, annotated(map[string]string{"modelwarm.io/cache": "qwen"})))
	if got == nil {
		t.Fatal("denied")
	}
	if want := withModel("qwen", revA); !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("got  %s\nwant %s", mustJSON(t, got), mustJSON(t, want))
	}
}

// withCompileCache adds to want, a pod withModel gives, what the webhook adds for a cache that opted in to the
// compile cache: the volume, its mount and the variables in the vllm container, and the key the controller computes
// from the pod as the API server stores it.
func withCompileCache(t *testing.T, want *corev1.Pod, rev string) *corev1.Pod {
	t.Helper()
	want.Spec.Volumes = append(want.Spec.Volumes, corev1.Volume{Name: "modelwarm-compile-cache", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
		Driver: "modelwarm.io", ReadOnly: ptr.To(false), VolumeAttributes: map[string]string{"revision": rev, "compileKey": ""},
	}}})
	c := &want.Spec.Containers[slices.IndexFunc(want.Spec.Containers, func(c corev1.Container) bool { return c.Name == "vllm" })]
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "modelwarm-compile-cache", MountPath: "/var/cache/modelwarm"})
	c.Env = append(c.Env, corev1.EnvVar{Name: "VLLM_CACHE_ROOT", Value: "/var/cache/modelwarm/vllm"}, corev1.EnvVar{Name: "TRITON_CACHE_DIR", Value: "/var/cache/modelwarm/triton"})
	setKey(t, want)
	return want
}

// setKey writes the pod key of p into its compile cache volume.
func setKey(t *testing.T, p *corev1.Pod) {
	t.Helper()
	key, err := compilekey.PodKey(p, "")
	if err != nil {
		t.Fatal(err)
	}
	p.Spec.Volumes[slices.IndexFunc(p.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == "modelwarm-compile-cache" })].CSI.VolumeAttributes["compileKey"] = key.String()
}

func TestOptedInPodGetsTheCompileCache(t *testing.T) {
	// The sidecar is the engine container with another name and image, so it has the model as the engine has.
	sidecar := func(p *corev1.Pod) {
		proxy := p.Spec.Containers[0]
		proxy.Name, proxy.Image = "proxy", "envoy"
		proxy.Env, proxy.VolumeMounts = slices.Clone(proxy.Env), slices.Clone(proxy.VolumeMounts)
		p.Spec.Containers = slices.Insert(p.Spec.Containers, 0, proxy)
	}
	for _, tc := range []struct {
		name string
		edit func(*corev1.Pod)
	}{
		{"the template", func(*corev1.Pod) {}},
		// Only the engine writes compiled code, and capture refuses a pod where another container mounts the volume.
		{"a sidecar before the engine", sidecar},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := annotated(map[string]string{"modelwarm.io/cache": "qwen-cc"}, tc.edit)
			_, got := admit(t, cluster(t), "team-a", mustJSON(t, in))
			if got == nil {
				t.Fatal("denied")
			}
			want := withModel("qwen-cc", revC)
			tc.edit(want)
			if want = withCompileCache(t, want, revC); !equality.Semantic.DeepEqual(got, want) {
				t.Errorf("got  %s\nwant %s", mustJSON(t, got), mustJSON(t, want))
			}
		})
	}
}

func TestNoCompileCache(t *testing.T) {
	sets := func(e corev1.EnvVar) func(*corev1.Pod) {
		return func(p *corev1.Pod) { p.Spec.Containers[0].Env = append(p.Spec.Containers[0].Env, e) }
	}
	fromConfigMap := corev1.EnvVar{Name: "TRITON_CACHE_DIR", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "triton"}, Key: "dir",
	}}}
	for _, tc := range []struct {
		name  string
		on    bool
		cache string
		rev   string
		edit  func(*corev1.Pod)
	}{
		{"not opted in", true, "qwen", revA, func(*corev1.Pod) {}},
		{"off in the cluster", false, "qwen-cc", revC, func(*corev1.Pod) {}},
		{"container sets VLLM_CACHE_ROOT", true, "qwen-cc", revC, sets(corev1.EnvVar{Name: "VLLM_CACHE_ROOT", Value: "/cache"})},
		{"container sets TRITON_CACHE_DIR from a ConfigMap", true, "qwen-cc", revC, sets(fromConfigMap)},
		{"no engine ModelWarm knows", true, "qwen-cc", revC, func(p *corev1.Pod) { p.Spec.Containers[0].Image = "sglang" }},
		// The CSI driver would refuse the volume, and the pod would never start.
		{"left out of the revision's compile namespaces", true, "crowded", revD, func(*corev1.Pod) {}},
		{"not placed yet", true, "unplaced", revE, func(*corev1.Pod) {}},
		{"cache being deleted", true, "leaving", revF, func(*corev1.Pod) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := annotated(map[string]string{"modelwarm.io/cache": tc.cache}, tc.edit)
			_, got := admitBy(t, NewPods(cluster(t), prometheus.NewRegistry(), tc.on), "team-a", mustJSON(t, in))
			if got == nil {
				t.Fatal("denied")
			}
			want := withModel(tc.cache, tc.rev)
			if tc.edit(want); !equality.Semantic.DeepEqual(got, want) {
				t.Errorf("got  %s\nwant %s", mustJSON(t, got), mustJSON(t, want))
			}
		})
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

// The API server calls the webhook again when another webhook changed the pod after it, and a pod may be copied from
// a running one. Either way the pod ends with the key of the pod the webhook lets through.
func TestCompileCacheAdmittedAgain(t *testing.T) {
	_, first := admit(t, cluster(t), "team-a", mustJSON(t, annotated(map[string]string{"modelwarm.io/cache": "qwen-cc"})))
	if first == nil {
		t.Fatal("denied")
	}
	if _, again := admit(t, cluster(t), "team-a", mustJSON(t, first)); !equality.Semantic.DeepEqual(first, again) {
		t.Errorf("second admission changed the pod:\n%s\n%s", mustJSON(t, first), mustJSON(t, again))
	}

	// An injector that adds a variable after the webhook's may refer to them, so they stay before it.
	injected := first.DeepCopy()
	injected.Spec.Containers[0].Env = append(injected.Spec.Containers[0].Env, corev1.EnvVar{Name: "KERNELS", Value: "$(VLLM_CACHE_ROOT)/kernels"})
	_, again := admit(t, cluster(t), "team-a", mustJSON(t, injected))
	want := injected.DeepCopy()
	if setKey(t, want); !equality.Semantic.DeepEqual(again, want) {
		t.Errorf("after an injector, got  %s\nwant %s", mustJSON(t, again), mustJSON(t, want))
	}
	if want.Spec.Volumes[1].CSI.VolumeAttributes["compileKey"] == first.Spec.Volumes[1].CSI.VolumeAttributes["compileKey"] {
		t.Error("the key did not change with the engine container")
	}
	if _, third := admit(t, cluster(t), "team-a", mustJSON(t, again)); !equality.Semantic.DeepEqual(again, third) {
		t.Errorf("third admission changed the pod:\n%s\n%s", mustJSON(t, again), mustJSON(t, third))
	}

	optedOut := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(modelCache("team-a", "qwen-cc", revC), revision(revC, "team-a")).Build()
	_, copied := admit(t, optedOut, "team-a", mustJSON(t, first))
	if want := withModel("qwen-cc", revC); !equality.Semantic.DeepEqual(copied, want) {
		t.Errorf("a copy made after the opt-out kept the compile cache:\n%s\nwant %s", mustJSON(t, copied), mustJSON(t, want))
	}

	own := first.DeepCopy()
	own.Spec.Containers[0].Env[slices.IndexFunc(own.Spec.Containers[0].Env, func(e corev1.EnvVar) bool { return e.Name == "VLLM_CACHE_ROOT" })].Value = "/cache"
	_, copied = admit(t, cluster(t), "team-a", mustJSON(t, own))
	want = withModel("qwen-cc", revC)
	want.Spec.Containers[0].Env = append(want.Spec.Containers[0].Env, corev1.EnvVar{Name: "VLLM_CACHE_ROOT", Value: "/cache"})
	if !equality.Semantic.DeepEqual(copied, want) {
		t.Errorf("a copy whose engine sets VLLM_CACHE_ROOT itself:\n%s\nwant %s", mustJSON(t, copied), mustJSON(t, want))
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
	unset := writable("m", revA)
	unset.CSI.ReadOnly = nil
	keyless := writable("m", revC)
	delete(keyless.CSI.VolumeAttributes, "compileKey")
	badKey := writable("m", revC)
	badKey.CSI.VolumeAttributes["compileKey"] = "../../etc"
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
		{"hand-written volume without a revision", annotated(nil, volume(modelVolume("m", ""))),
			`volume m: volume attribute "revision": manifest: invalid revision name ""`},
		{"hand-written volume of a malformed revision", annotated(nil, volume(modelVolume("m", "../hf-a"))),
			`volume m: volume attribute "revision": manifest: invalid revision name "../hf-a"`},
		{"annotated, with another namespace's volume", annotated(cache("qwen"), volume(modelVolume("m", revB))), "volume m: namespace team-a may not use"},
		{"compile cache volume name in use", annotated(cache("qwen"), volume(corev1.Volume{Name: "modelwarm-compile-cache"})), "reserved for the compile cache"},
		{"compile cache path in use", annotated(cache("qwen-cc"), func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "x", MountPath: "/var/cache/modelwarm/"}}
		}), "container vllm already mounts volume x at /var/cache/modelwarm"},
		{"hand-written read-write volume of a revision the namespace did not opt in for", annotated(nil, volume(writable("m", revA))),
			`volume m is read-write, and namespace team-a has no ModelCache of revision "` + revA + `" with compileCache: Capture`},
		{"hand-written volume without readOnly", annotated(nil, volume(unset)), "volume m is read-write"},
		{"hand-written read-write volume of a revision the namespace is left out of", annotated(nil, volume(writable("m", revD))),
			`no ModelCache of revision "` + revD + `" with compileCache: Capture and CompileCache=True`},
		{"hand-written read-write volume of a revision not placed yet", annotated(nil, volume(writable("m", revE))),
			`no ModelCache of revision "` + revE + `" with compileCache: Capture and CompileCache=True`},
		{"hand-written read-write volume of a cache being deleted", annotated(nil, volume(writable("m", revF))),
			`no ModelCache of revision "` + revF + `" with compileCache: Capture and CompileCache=True`},
		// The CSI driver refuses these whatever the cluster holds, so the pod would wait in ContainerCreating for good.
		{"hand-written read-write volume without a compile key", annotated(nil, volume(keyless)),
			`volume m: model volumes are read-only: set readOnly: true on the csi volume, or the "compileKey" attribute on a compile cache volume`},
		{"hand-written read-write volume with a malformed compile key", annotated(nil, volume(badKey)),
			`volume m: volume attribute "compileKey": compilekey: "../../etc" is not a pod key`},
		{"hand-written read-write volume without a revision", annotated(nil, volume(writable("m", ""))),
			`volume m: volume attribute "revision": manifest: invalid revision name ""`},
		{"hand-written read-write volume of a malformed revision", annotated(nil, volume(writable("m", "../hf-a"))),
			`volume m: volume attribute "revision": manifest: invalid revision name "../hf-a"`},
		{"two hand-written read-write volumes", annotated(nil, volume(writable("m", revC)), volume(writable("n", revC))),
			"volumes m and n are read-write, and a pod has at most one compile cache volume"},
		{"a hand-written read-write volume beside the webhook's", annotated(cache("qwen-cc"), volume(writable("m", revC))),
			"volumes m and modelwarm-compile-cache are read-write, and a pod has at most one compile cache volume"},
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

// writable is a compile cache volume as a pod's author could write it, with a well-formed key.
func writable(name, rev string) corev1.Volume {
	v := modelVolume(name, rev)
	v.CSI.ReadOnly = ptr.To(false)
	v.CSI.VolumeAttributes["compileKey"] = "sha256:" + strings.Repeat("0", 64)
	return v
}

func TestHandWrittenVolumeIsLeftAlone(t *testing.T) {
	for name, v := range map[string]corev1.Volume{"read-only": modelVolume("m", revA), "read-write, opted in": writable("m", revC)} {
		in := annotated(nil, func(p *corev1.Pod) { p.Spec.Volumes = []corev1.Volume{v} })
		resp, _ := admit(t, cluster(t), "team-a", mustJSON(t, in))
		if !resp.Allowed || len(resp.Patches) != 0 || resp.Patch != nil {
			t.Errorf("%s: allowed=%v patches=%v", name, resp.Allowed, resp.Patches)
		}
	}
}

func TestReadWriteVolumeWhileTheCompileCacheIsOff(t *testing.T) {
	in := annotated(nil, func(p *corev1.Pod) { p.Spec.Volumes = []corev1.Volume{writable("m", revC)} })
	resp, _ := admitBy(t, NewPods(cluster(t), prometheus.NewRegistry(), false), "team-a", mustJSON(t, in))
	if resp.Allowed || !strings.Contains(resp.Result.Message, "volume m is read-write, and the compile cache is off in this cluster") {
		t.Errorf("allowed=%v %q", resp.Allowed, resp.Result.Message)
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
	noList := interceptor.NewClient(cluster(t).(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return context.DeadlineExceeded
		},
	})
	writer := annotated(nil, func(p *corev1.Pod) { p.Spec.Volumes = []corev1.Volume{writable("m", revC)} })
	if resp, _ := admit(t, noList, "team-a", mustJSON(t, writer)); resp.Allowed || resp.Result.Code != http.StatusInternalServerError {
		t.Errorf("opt-in: allowed=%v code=%d, want a 500", resp.Allowed, resp.Result.Code)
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
	p := NewPods(reader, prometheus.NewRegistry(), true)
	for _, cache := range []string{"qwen", "nope", "theirs", "broken"} {
		admitBy(t, p, "team-a", mustJSON(t, annotated(map[string]string{"modelwarm.io/cache": cache})))
	}
	for result, want := range map[string]float64{"allowed": 1, "denied": 2, "error": 1} {
		if got := testutil.ToFloat64(p.requests.WithLabelValues(result)); got != want {
			t.Errorf("%s = %v, want %v", result, got, want)
		}
	}
}

// capturable is a vllm container that can be captured: its image holds a digest and it has a readinessProbe.
func capturable(p *corev1.Pod) {
	p.Spec.Containers[0].Image = "vllm/vllm-openai@sha256:" + strings.Repeat("1", 64)
	p.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
}

func gates(p *corev1.Pod) []string {
	var out []string
	for _, g := range p.Spec.ReadinessGates {
		out = append(out, string(g.ConditionType))
	}
	return out
}

func TestACapturablePodGetsTheGate(t *testing.T) {
	in := annotated(map[string]string{"modelwarm.io/cache": "qwen-cc"}, capturable, func(p *corev1.Pod) {
		p.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: "example.com/lb"}}
	})
	_, got := admit(t, cluster(t), "team-a", mustJSON(t, in))
	if got == nil {
		t.Fatal("denied")
	}
	want := withModel("qwen-cc", revC)
	capturable(want)
	want = withCompileCache(t, want, revC)
	want.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: "example.com/lb"}, {ConditionType: "modelwarm.io/compile-cache"}}
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("got  %s\nwant %s", mustJSON(t, got), mustJSON(t, want))
	}
	// Reinvoked, or copied from a running pod: one gate, in its place.
	if _, again := admit(t, cluster(t), "team-a", mustJSON(t, got)); !equality.Semantic.DeepEqual(got, again) {
		t.Errorf("second admission changed the pod:\n%s\n%s", mustJSON(t, got), mustJSON(t, again))
	}
}

// A pod that cannot be captured gets the volume without the gate. The controller records it as skipped.
func TestAnUncapturablePodGetsNoGate(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*corev1.Pod)
	}{
		{"an image tag", func(p *corev1.Pod) { p.Spec.Containers[0].Image = "vllm/vllm-openai:v0.35.0" }},
		{"no readinessProbe", func(p *corev1.Pod) { p.Spec.Containers[0].ReadinessProbe = nil }},
		{"an init container mounts the volume", func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "peek", Image: "busybox", VolumeMounts: []corev1.VolumeMount{{Name: "modelwarm-compile-cache", MountPath: "/c"}}}}
		}},
		{"hostPID", func(p *corev1.Pod) { p.Spec.HostPID = true }},
		{"shareProcessNamespace", func(p *corev1.Pod) { p.Spec.ShareProcessNamespace = ptr.To(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := annotated(map[string]string{"modelwarm.io/cache": "qwen-cc"}, capturable, tc.edit)
			_, got := admit(t, cluster(t), "team-a", mustJSON(t, in))
			if got == nil {
				t.Fatal("denied")
			}
			if len(got.Spec.ReadinessGates) != 0 || compilekey.Volume(got) == nil {
				t.Errorf("gates %v, volume %v; want the volume and no gate", gates(got), compilekey.Volume(got))
			}
		})
	}
}

// A gate an earlier admission added goes with the reason for it: the volume, or a pod that can be captured.
func TestTheGateGoesWhenItNoLongerHolds(t *testing.T) {
	_, first := admit(t, cluster(t), "team-a", mustJSON(t, annotated(map[string]string{"modelwarm.io/cache": "qwen-cc"}, capturable)))
	if first == nil || len(first.Spec.ReadinessGates) != 1 {
		t.Fatalf("the first admission gave no gate: %v", first)
	}
	tagged := first.DeepCopy()
	tagged.Spec.Containers[0].Image = "vllm/vllm-openai:latest"
	if _, again := admit(t, cluster(t), "team-a", mustJSON(t, tagged)); len(again.Spec.ReadinessGates) != 0 {
		t.Errorf("after another webhook set a tag, gates %v, want none", gates(again))
	}
	optedOut := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(modelCache("team-a", "qwen-cc", revC), revision(revC, "team-a")).Build()
	if _, copied := admit(t, optedOut, "team-a", mustJSON(t, first)); len(copied.Spec.ReadinessGates) != 0 || compilekey.Volume(copied) != nil {
		t.Errorf("a copy made after the opt-out has gates %v and volume %v, want neither", gates(copied), compilekey.Volume(copied))
	}
}

// The webhook leaves a hand-written volume, and a hand-written gate on a pod with the revision label, to the pod's
// author: the controller sees the pod through the label, and refuses a gated pod whose key it does not compute itself.
func TestHandWrittenGateIsLeftAlone(t *testing.T) {
	in := annotated(nil, capturable, func(p *corev1.Pod) {
		p.Labels = map[string]string{"modelwarm.io/revision": revC}
		p.Spec.Volumes = []corev1.Volume{writable("m", revC)}
		p.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: "modelwarm.io/compile-cache"}}
	})
	if resp, _ := admit(t, cluster(t), "team-a", mustJSON(t, in)); !resp.Allowed || len(resp.Patches) != 0 {
		t.Errorf("a pod without the annotation: allowed=%v patches=%v", resp.Allowed, resp.Patches)
	}
}

// The controller lists and watches pods through the revision label, so it would never open the gate of a pod without it.
func TestAGateWithoutTheRevisionLabelIsRefused(t *testing.T) {
	for name, edit := range map[string]func(*corev1.Pod){
		"with a compile cache volume": func(p *corev1.Pod) { p.Spec.Volumes = []corev1.Volume{writable("m", revC)} },
		"alone":                       func(*corev1.Pod) {},
	} {
		in := annotated(nil, capturable, edit, func(p *corev1.Pod) {
			p.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: "modelwarm.io/compile-cache"}}
		})
		resp, _ := admit(t, cluster(t), "team-a", mustJSON(t, in))
		if resp.Allowed || !strings.Contains(resp.Result.Message, "modelwarm.io/revision") {
			t.Errorf("%s: allowed=%v %q, want refused for want of the label", name, resp.Allowed, resp.Result.Message)
		}
	}
}
