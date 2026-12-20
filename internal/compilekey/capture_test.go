package compilekey_test

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
)

func TestCapturable(t *testing.T) {
	compileMount := []corev1.VolumeMount{{Name: "modelwarm-compile", MountPath: "/cache"}}
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
		want   compilekey.Reason // empty when the pod can be captured
	}{
		{"the template", func(*corev1.Pod) {}, ""},
		{"an image with a tag and a digest", func(p *corev1.Pod) { engine(p).Image = "docker.io/vllm/vllm-openai:v0.35.0@" + digest }, ""},
		{"a sidecar that mounts the model and the token", func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "modelwarm-model", MountPath: "/models/qwen"})
		}, ""},

		{"an image with a tag", func(p *corev1.Pod) { engine(p).Image = "docker.io/vllm/vllm-openai:v0.35.0" }, compilekey.ImageNotPinned},
		{"an image with a short digest", func(p *corev1.Pod) { engine(p).Image = "docker.io/vllm/vllm-openai@sha256:1111" }, compilekey.ImageNotPinned},
		{"an image with another algorithm", func(p *corev1.Pod) {
			engine(p).Image = "docker.io/vllm/vllm-openai@sha512:" + digest[len("sha256:"):] + digest[len("sha256:"):]
		}, compilekey.ImageNotPinned},

		{"no readinessProbe", func(p *corev1.Pod) { engine(p).ReadinessProbe = nil }, compilekey.NoReadinessProbe},

		{"another container mounts the compile cache volume", func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, compileMount...)
		}, compilekey.VolumeShared},
		{"an init container mounts it", func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "warm", Image: "busybox", VolumeMounts: compileMount}}
		}, compilekey.VolumeShared},
		{"a sidecar mounts it", func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "log", Image: "busybox", RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), VolumeMounts: compileMount}}
		}, compilekey.VolumeShared},
		{"an ephemeral container mounts it", func(p *corev1.Pod) {
			p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "busybox", VolumeMounts: compileMount}}}
		}, compilekey.VolumeShared},

		{"shareProcessNamespace", func(p *corev1.Pod) { p.Spec.ShareProcessNamespace = ptr.To(true) }, compilekey.ProcessesShared},
		{"hostPID", func(p *corev1.Pod) { p.Spec.HostPID = true }, compilekey.ProcessesShared},

		{"a tag and no readinessProbe gives the first condition", func(p *corev1.Pod) {
			engine(p).Image = "docker.io/vllm/vllm-openai:v0.35.0"
			engine(p).ReadinessProbe = nil
		}, compilekey.ImageNotPinned},
	} {
		p := replica("qwen-1", "kube-api-access-x7k2q")
		tc.change(p)
		err := compilekey.Capturable(p, "engine")
		var u *compilekey.Uncapturable
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v, want it captured", tc.name, err)
		case tc.want != "" && !errors.As(err, &u):
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		case tc.want != "" && u.Reason != tc.want:
			t.Errorf("%s: reason %s, want %s", tc.name, u.Reason, tc.want)
		}
	}
}

func TestCapturableNeedsAnEngine(t *testing.T) {
	var u *compilekey.Uncapturable
	if err := compilekey.Capturable(replica("qwen-1", "kube-api-access-x7k2q"), "proxy"); err == nil || errors.As(err, &u) {
		t.Errorf("the proxy as the engine: %v, want an error that names no condition", err)
	}
}
