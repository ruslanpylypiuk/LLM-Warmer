package compilekey_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const (
	digest   = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	revision = "hf-c30245698e321974"
	saPath   = "/var/run/secrets/kubernetes.io/serviceaccount"
)

// replica is one pod of a Deployment as the API server stores it after every admission plugin ran: the webhook's
// model and compile cache volumes, the ServiceAccount plugin's token volume under a name made up for this pod, and a
// sidecar.
func replica(name, tokenVolume string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team-a", UID: types.UID("uid-" + name)},
		Spec: corev1.PodSpec{
			ServiceAccountName: "default",
			NodeName:           "node-" + name,
			Containers: []corev1.Container{
				{Name: "proxy", Image: "envoy:v1", VolumeMounts: []corev1.VolumeMount{{Name: tokenVolume, MountPath: saPath, ReadOnly: true}}},
				{
					Name:    "engine",
					Image:   "docker.io/vllm/vllm-openai@" + digest,
					Command: []string{"vllm", "serve"},
					Args:    []string{"/models/qwen", "--max-model-len", "8192"},
					Env: []corev1.EnvVar{
						{Name: "MODELWARM_MODEL_PATH", Value: "/models/qwen"},
						{Name: "VLLM_CACHE_ROOT", Value: "/var/cache/modelwarm/vllm"},
						{Name: "TRITON_CACHE_DIR", Value: "/var/cache/modelwarm/triton"},
						{Name: "VLLM_DTYPE", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "vllm-flags"}, Key: "dtype",
						}}},
						{Name: "VLLM_HOST_IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"}}},
					},
					Resources: corev1.ResourceRequirements{
						Limits:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("30Gi")},
						Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("30Gi")},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "modelwarm-model", MountPath: "/models/qwen", ReadOnly: true},
						{Name: "modelwarm-compile", MountPath: "/var/cache/modelwarm"},
						{Name: "chat-template", MountPath: "/etc/vllm"},
						{Name: "shm", MountPath: "/dev/shm"},
						{Name: tokenVolume, MountPath: saPath, ReadOnly: true},
					},
					ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(8000)}}},
				},
			},
			Volumes: []corev1.Volume{
				{Name: "modelwarm-model", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
					Driver: v1alpha1.CSIDriver, ReadOnly: ptr.To(true), VolumeAttributes: map[string]string{v1alpha1.CSIRevisionAttribute: revision},
				}}},
				{Name: "modelwarm-compile", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
					Driver: v1alpha1.CSIDriver, ReadOnly: ptr.To(false), VolumeAttributes: map[string]string{v1alpha1.CSIRevisionAttribute: revision, compilekey.Attribute: ""},
				}}},
				{Name: "chat-template", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "qwen-chat-template"},
				}}},
				{Name: "shm", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
				{Name: tokenVolume, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{
						{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{ExpirationSeconds: ptr.To[int64](3607), Path: "token"}},
						{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}},
					},
					DefaultMode: ptr.To[int32](0o644),
				}}},
			},
		},
		Status: corev1.PodStatus{PodIP: "10.0.0." + name[len(name)-1:]},
	}
}

func engine(p *corev1.Pod) *corev1.Container { return &p.Spec.Containers[1] }

func volume(p *corev1.Pod, name string) *corev1.Volume {
	return &p.Spec.Volumes[slices.IndexFunc(p.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == name })]
}

func setEnv(p *corev1.Pod, e corev1.EnvVar) {
	c := engine(p)
	c.Env[slices.IndexFunc(c.Env, func(have corev1.EnvVar) bool { return have.Name == e.Name })] = e
}

func podKey(t *testing.T, p *corev1.Pod) compilekey.Key {
	t.Helper()
	k, err := compilekey.PodKey(p, "engine")
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestOneTemplateGivesOneKey(t *testing.T) {
	want := podKey(t, replica("qwen-7d9f-1", "kube-api-access-x7k2q"))

	other := replica("qwen-7d9f-2", "kube-api-access-p9r4t")
	slices.Reverse(other.Spec.Volumes)
	slices.Reverse(engine(other).VolumeMounts)
	if got := podKey(t, other); got != want {
		t.Errorf("another replica, with its own token volume, pod IP and node, and its lists in another order: key %s, want %s", got, want)
	}

	written := replica("qwen-7d9f-3", "kube-api-access-m2n8w")
	volume(written, "modelwarm-compile").CSI.VolumeAttributes[compilekey.Attribute] = want.String()
	if got := podKey(t, written); got != want {
		t.Errorf("with the key written into the compile cache volume: key %s, want %s", got, want)
	}

	if got, err := compilekey.PodKey(replica("qwen-7d9f-4", "kube-api-access-a1b2c"), ""); err != nil || got != want {
		t.Errorf("with no container named: key %s, %v; want %s", got, err, want)
	}
}

func TestEachFieldGivesAnotherKey(t *testing.T) {
	base := podKey(t, replica("qwen-1", "kube-api-access-x7k2q"))
	seen := map[compilekey.Key]string{base: "the template"}
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
	}{
		{"image digest", func(p *corev1.Pod) { engine(p).Image = strings.Replace(engine(p).Image, "1111", "2222", 1) }},
		{"image name", func(p *corev1.Pod) { engine(p).Image = "ghcr.io/acme/vllm@" + digest }},
		{"command", func(p *corev1.Pod) {
			engine(p).Command = []string{"python3", "-m", "vllm.entrypoints.openai.api_server"}
		}},
		{"an argument", func(p *corev1.Pod) { engine(p).Args[2] = "4096" }},
		{"an added argument", func(p *corev1.Pod) { engine(p).Args = append(engine(p).Args, "--tensor-parallel-size", "2") }},
		{"a variable's value", func(p *corev1.Pod) { setEnv(p, corev1.EnvVar{Name: "MODELWARM_MODEL_PATH", Value: "/models/qwen3"}) }},
		{"an added variable", func(p *corev1.Pod) {
			engine(p).Env = append(engine(p).Env, corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"})
		}},
		{"envFrom", func(p *corev1.Pod) {
			engine(p).EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "vllm-env"}}}}
		}},
		{"workingDir", func(p *corev1.Pod) { engine(p).WorkingDir = "/srv" }},
		{"a mount's path", func(p *corev1.Pod) { engine(p).VolumeMounts[0].MountPath = "/models/qwen2" }},
		{"a mount's subPath", func(p *corev1.Pod) { engine(p).VolumeMounts[2].SubPath = "qwen" }},
		{"an added mount", func(p *corev1.Pod) {
			engine(p).VolumeMounts = append(engine(p).VolumeMounts, corev1.VolumeMount{Name: "shm", MountPath: "/tmp"})
		}},
		{"a mounted volume's definition", func(p *corev1.Pod) { volume(p, "shm").EmptyDir.SizeLimit = ptr.To(resource.MustParse("8Gi")) }},
		{"the model revision", func(p *corev1.Pod) {
			volume(p, "modelwarm-model").CSI.VolumeAttributes[v1alpha1.CSIRevisionAttribute] = "hf-0000000000000000"
		}},
		{"the GPU count", func(p *corev1.Pod) { engine(p).Resources.Limits["nvidia.com/gpu"] = resource.MustParse("2") }},
		{"a MIG profile", func(p *corev1.Pod) {
			delete(engine(p).Resources.Limits, "nvidia.com/gpu")
			engine(p).Resources.Limits["nvidia.com/mig-1g.10gb"] = resource.MustParse("1")
		}},
	} {
		p := replica("qwen-1", "kube-api-access-x7k2q")
		tc.change(p)
		got := podKey(t, p)
		if prev, ok := seen[got]; ok {
			t.Errorf("%s: key %s, the same as %s", tc.name, got, prev)
		}
		seen[got] = tc.name
	}
}

func TestValueFromCountsByReference(t *testing.T) {
	base := podKey(t, replica("qwen-1", "kube-api-access-x7k2q"))
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
		same   bool
	}{
		{"the value behind status.podIP", func(p *corev1.Pod) { p.Status.PodIP = "10.9.9.9" }, true},
		{"another ConfigMap", func(p *corev1.Pod) {
			setEnv(p, corev1.EnvVar{Name: "VLLM_DTYPE", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "vllm-flags-v2"}, Key: "dtype",
			}}})
		}, false},
		{"another key of the ConfigMap", func(p *corev1.Pod) {
			setEnv(p, corev1.EnvVar{Name: "VLLM_DTYPE", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "vllm-flags"}, Key: "dtype-a10g",
			}}})
		}, false},
		{"the ConfigMap's value written in place of the reference", func(p *corev1.Pod) {
			setEnv(p, corev1.EnvVar{Name: "VLLM_DTYPE", Value: "bfloat16"})
		}, false},
		{"another ConfigMap behind a volume", func(p *corev1.Pod) { volume(p, "chat-template").ConfigMap.Name = "qwen-chat-template-v2" }, false},
	} {
		p := replica("qwen-1", "kube-api-access-x7k2q")
		tc.change(p)
		if got := podKey(t, p); (got == base) != tc.same {
			t.Errorf("%s: key %s, template's %s; want the same key %v", tc.name, got, base, tc.same)
		}
	}
}

func TestCPUAndMemoryChangeNothing(t *testing.T) {
	want := podKey(t, replica("qwen-1", "kube-api-access-x7k2q"))
	for _, tc := range []struct {
		name   string
		change func(*corev1.ResourceRequirements)
	}{
		{"other requests", func(r *corev1.ResourceRequirements) {
			r.Requests[corev1.ResourceCPU] = resource.MustParse("7500m")
			r.Requests[corev1.ResourceMemory] = resource.MustParse("40Gi")
		}},
		{"other limits", func(r *corev1.ResourceRequirements) {
			r.Limits[corev1.ResourceCPU] = resource.MustParse("8")
			r.Limits[corev1.ResourceMemory] = resource.MustParse("60Gi")
		}},
		{"none", func(r *corev1.ResourceRequirements) {
			for _, l := range []corev1.ResourceList{r.Requests, r.Limits} {
				delete(l, corev1.ResourceCPU)
				delete(l, corev1.ResourceMemory)
			}
		}},
	} {
		p := replica("qwen-1", "kube-api-access-x7k2q")
		tc.change(&engine(p).Resources)
		if got := podKey(t, p); got != want {
			t.Errorf("%s for CPU and memory: key %s, want %s", tc.name, got, want)
		}
	}
}

func TestPodKeyNeedsAnEngine(t *testing.T) {
	for _, container := range []string{"proxy", "missing"} {
		if k, err := compilekey.PodKey(replica("qwen-1", "kube-api-access-x7k2q"), container); err == nil {
			t.Errorf("container %q: key %s, want an error", container, k)
		}
	}
}

// The key is stored in pods and NodeCaches and names trees on disk. A change to it must raise the schema.
func TestKeyIsStable(t *testing.T) {
	const want = "sha256:366fa766437dc63475bed1b6deffad3ba7f41ea4460cebd0f475a3620ada8437"
	if got := podKey(t, replica("qwen-1", "kube-api-access-x7k2q")).String(); got != want {
		t.Errorf("key %s, want %s", got, want)
	}
}

func TestParseKey(t *testing.T) {
	k := podKey(t, replica("qwen-1", "kube-api-access-x7k2q"))
	if got, err := compilekey.ParseKey(k.String()); err != nil || got != k {
		t.Errorf("ParseKey(%s) = %s, %v", k, got, err)
	}
	hex := strings.TrimPrefix(k.String(), "sha256:")
	for _, s := range []string{"", "sha256:", hex, "sha512:" + hex, "sha256:" + hex[1:], "sha256:" + hex + "00", "sha256:" + strings.ToUpper(hex), " sha256:" + hex} {
		if got, err := compilekey.ParseKey(s); err == nil {
			t.Errorf("ParseKey(%q) = %s, want an error", s, got)
		}
	}
}

func tree(t *testing.T) compilekey.Tree {
	t.Helper()
	m, err := manifest.ParseDigest("sha256:" + strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	return compilekey.Tree{
		Namespace: "team-a", ServiceAccount: "default", Revision: revision,
		Key:  podKey(t, replica("qwen-1", "kube-api-access-x7k2q")),
		Node: compilekey.NodeClass{GPUModels: []string{"NVIDIA A10G", "NVIDIA L4"}, DriverMajor: "570"}, Manifest: m,
	}
}

func TestTreeName(t *testing.T) {
	base := tree(t).Name()
	if !regexp.MustCompile(`^cc-[0-9a-f]{32}$`).MatchString(base) {
		t.Fatalf("name %q, want cc-<32 hex>", base)
	}
	// Stored in NodeCache entries and on disk. A change to it must raise the schema.
	if want := "cc-b599f6b83fd699e6e64d306a3ad9639f"; base != want {
		t.Errorf("name %s, want %s", base, want)
	}

	reordered := tree(t)
	reordered.Node.GPUModels = []string{"NVIDIA L4", "NVIDIA A10G", "NVIDIA L4"}
	if got := reordered.Name(); got != base {
		t.Errorf("GPU models in another order and repeated: name %s, want %s", got, base)
	}

	other := replica("qwen-1", "kube-api-access-x7k2q")
	engine(other).Args[2] = "4096"
	otherKey := podKey(t, other)
	otherManifest, err := manifest.ParseDigest("sha256:" + strings.Repeat("cd", 32))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{base: "the tree"}
	for _, tc := range []struct {
		name   string
		change func(*compilekey.Tree)
	}{
		{"namespace", func(tr *compilekey.Tree) { tr.Namespace = "team-b" }},
		{"service account", func(tr *compilekey.Tree) { tr.ServiceAccount = "admin" }},
		{"revision", func(tr *compilekey.Tree) { tr.Revision = "hf-0000000000000000" }},
		{"pod key", func(tr *compilekey.Tree) { tr.Key = otherKey }},
		{"a GPU model", func(tr *compilekey.Tree) { tr.Node.GPUModels = []string{"NVIDIA A10G"} }},
		{"driver major version", func(tr *compilekey.Tree) { tr.Node.DriverMajor = "580" }},
		{"manifest", func(tr *compilekey.Tree) { tr.Manifest = otherManifest }},
	} {
		tr := tree(t)
		tc.change(&tr)
		got := tr.Name()
		if prev, ok := seen[got]; ok {
			t.Errorf("another %s: name %s, the same as %s", tc.name, got, prev)
		}
		seen[got] = tc.name
	}
}

func TestVolumeIsTheOneWithTheAttribute(t *testing.T) {
	p := replica("vllm-0", "kube-api-access-abcde")
	if v := compilekey.Volume(p); v == nil || v.Name != "modelwarm-compile" {
		t.Fatalf("Volume = %v, want modelwarm-compile", v)
	}
	delete(volume(p, "modelwarm-compile").CSI.VolumeAttributes, compilekey.Attribute)
	if v := compilekey.Volume(p); v != nil {
		t.Errorf("a modelwarm.io volume without %s is %s, want none", compilekey.Attribute, v.Name)
	}
}

// The webhook and the driver take a read-only modelwarm.io volume for a model volume, whatever its attributes, so it is
// never the compile cache volume, and the key keeps its mount.
func TestAReadOnlyVolumeIsNoCompileVolume(t *testing.T) {
	p := replica("vllm-0", "kube-api-access-abcde")
	volume(p, "modelwarm-model").CSI.VolumeAttributes[compilekey.Attribute] = "sha256:" + strings.Repeat("2", 64)
	if v := compilekey.Volume(p); v == nil || v.Name != "modelwarm-compile" {
		t.Errorf("Volume = %v, want modelwarm-compile", v)
	}
	before := podKey(t, p)
	engine(p).VolumeMounts[0].MountPath = "/models/other"
	if podKey(t, p) == before {
		t.Error("the key left out the mount of a read-only volume with the attribute")
	}
	delete(volume(p, "modelwarm-compile").CSI.VolumeAttributes, compilekey.Attribute)
	if v := compilekey.Volume(p); v != nil {
		t.Errorf("Volume = %s, want none", v.Name)
	}
}
