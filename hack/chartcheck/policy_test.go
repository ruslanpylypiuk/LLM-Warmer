package chartcheck

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/agent/warm"
)

const (
	msgPullShape = "a pull reader has an activeDeadlineSeconds and no imagePullSecrets, and mounts its image only, at /image, with no lifecycle hooks, probes or workingDir"
	msgVolumes   = "a reader may mount only hostPaths of revisions in the store, or, as a pull reader that runs warm --image=/image as a user other than root, one image pinned by digest, and no service account token"
	msgWarm      = "a reader runs the agent image's warm subcommand, with no environment and no ports"
	msgReadOnly  = "a reader mounts its volumes read-only"
)

// refusals returns the messages of the validations of the modelwarm-readers policy in objs that refuse pod, created
// by the agent on node n1. It evaluates the expressions with cel-go on dynamic types, as they read: whether the API
// server compiles them within its cost limit is for the e2e, which installs the chart.
func refusals(t *testing.T, objs rendered, pod *corev1.Pod) []string {
	t.Helper()
	var pol *admissionv1.ValidatingAdmissionPolicy
	for _, p := range each[admissionv1.ValidatingAdmissionPolicy](t, objs, "ValidatingAdmissionPolicy") {
		if p.Name == "modelwarm-readers" {
			pol = &p
		}
	}
	if pol == nil {
		t.Fatal("no policy modelwarm-readers")
	}
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("variables", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, v := range pol.Spec.Validations {
		ast, iss := env.Compile(v.Expression)
		if iss.Err() != nil {
			t.Fatalf("%s: %v", v.Expression, iss.Err())
		}
		prg, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		if res, _, err := prg.Eval(map[string]any{"object": obj, "variables": map[string]any{"node": "n1"}}); err != nil || res.Value() != true {
			out = append(out, v.Message)
		}
	}
	return out
}

// pullReader is the pull reader the agent on n1 creates, with the agent image the chart in objs runs.
func pullReader(t *testing.T, objs rendered) *corev1.Pod {
	t.Helper()
	ds := each[struct {
		Spec struct {
			Template corev1.PodTemplateSpec `json:"template"`
		} `json:"spec"`
	}](t, objs, "DaemonSet")
	c := fake.NewClientBuilder().Build()
	ref := v1alpha1.ImageRef("registry.example.com/engine@sha256:" + strings.Repeat("ab", 32))
	pl := warm.NewPuller(c, c, warm.Config{NodeName: "n1", Namespace: nodeNs, Image: ds[0].Spec.Template.Spec.Containers[0].Image}, 15*time.Minute)
	if err := pl.Start(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: nodeNs, Name: warm.PullPodName("n1", ref)}, &pod); err != nil {
		t.Fatal(err)
	}
	return &pod
}

// The policy admits the agent's pull reader with image warming on, and refuses it with image warming off. It refuses
// each change to the reader that would let it run more than the agent's warm --image: a reader is limited by the rule
// for pull readers and by the rules for every reader.
func TestReaderPolicyLimitsThePullReader(t *testing.T) {
	objs := renderOn(t, on, "imageWarm.enabled=true")
	honest := pullReader(t, objs)
	if r := refusals(t, objs, honest); len(r) != 0 {
		t.Fatalf("the agent's pull reader is refused: %q", r)
	}
	if r := refusals(t, renderOn(t, on), honest); !slices.Contains(r, "a reader may mount only hostPaths of revisions in the store, and no service account token") {
		t.Errorf("with image warming off, the pull reader is refused by %q, want the hostPath rule", r)
	}
	exec := &corev1.ExecAction{Command: []string{"/image/payload"}}
	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: exec}}
	for _, tc := range []struct {
		name   string
		change func(p *corev1.Pod, c *corev1.Container)
		want   string
	}{
		{"a second mount", func(_ *corev1.Pod, c *corev1.Container) {
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "image", MountPath: "/other", ReadOnly: true})
		}, msgPullShape},
		{"a mount elsewhere", func(_ *corev1.Pod, c *corev1.Container) { c.VolumeMounts[0].MountPath = "/usr/local/sbin" }, msgPullShape},
		{"no mount", func(_ *corev1.Pod, c *corev1.Container) { c.VolumeMounts = nil }, msgPullShape},
		{"a writable mount", func(_ *corev1.Pod, c *corev1.Container) { c.VolumeMounts[0].ReadOnly = false }, msgReadOnly},
		{"a command", func(_ *corev1.Pod, c *corev1.Container) { c.Command = []string{"/image/payload"} }, msgWarm},
		{"a postStart hook", func(_ *corev1.Pod, c *corev1.Container) {
			c.Lifecycle = &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{Exec: exec}}
		}, msgPullShape},
		{"a liveness probe", func(_ *corev1.Pod, c *corev1.Container) { c.LivenessProbe = probe }, msgPullShape},
		{"a readiness probe", func(_ *corev1.Pod, c *corev1.Container) { c.ReadinessProbe = probe }, msgPullShape},
		{"a startup probe", func(_ *corev1.Pod, c *corev1.Container) { c.StartupProbe = probe }, msgPullShape},
		{"a workingDir", func(_ *corev1.Pod, c *corev1.Container) { c.WorkingDir = "/image" }, msgPullShape},
		{"env", func(_ *corev1.Pod, c *corev1.Container) {
			c.Env = []corev1.EnvVar{{Name: "LD_PRELOAD", Value: "/image/x.so"}}
		}, msgWarm},
		{"envFrom", func(_ *corev1.Pod, c *corev1.Container) {
			c.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "x"}}}}
		}, msgWarm},
		{"ports", func(_ *corev1.Pod, c *corev1.Container) { c.Ports = []corev1.ContainerPort{{ContainerPort: 8080}} }, msgWarm},
		{"an imagePullSecret", func(p *corev1.Pod, _ *corev1.Container) {
			p.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "any-secret-in-the-node-namespace"}}
		}, msgPullShape},
		{"no activeDeadlineSeconds", func(p *corev1.Pod, _ *corev1.Container) { p.Spec.ActiveDeadlineSeconds = nil }, msgPullShape},
		{"a tag", func(p *corev1.Pod, _ *corev1.Container) {
			p.Spec.Volumes[0].Image.Reference = "registry.example.com/engine:v1"
		}, msgVolumes},
		{"UID 0", func(p *corev1.Pod, _ *corev1.Container) { p.Spec.SecurityContext.RunAsUser = ptr.To[int64](0) }, msgVolumes},
		{"other args", func(_ *corev1.Pod, c *corev1.Container) { c.Args = []string{"warm", "--image=/elsewhere"} }, msgVolumes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := honest.DeepCopy()
			tc.change(p, &p.Spec.Containers[0])
			if r := refusals(t, objs, p); !slices.Contains(r, tc.want) {
				t.Errorf("refused by %q, want %q", r, tc.want)
			}
		})
	}
}
