package compilekey

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// Reason names the capture condition a pod fails. It is CamelCase, so it can be the reason of a pod condition.
type Reason string

const (
	// ImageNotPinned: the engine's image holds no sha256 digest. A tag can move to an image with other native
	// libraries, and no key covers those.
	ImageNotPinned Reason = "ImageNotPinned"
	// NoReadinessProbe: without one the kubelet calls the engine ready before it has compiled.
	NoReadinessProbe Reason = "NoReadinessProbe"
	// VolumeShared: another container mounts the compile cache volume. Init containers, sidecars and ephemeral
	// containers count.
	VolumeShared Reason = "CompileVolumeShared"
	// ProcessesShared: the pod sets shareProcessNamespace or hostPID, so another container can reach the engine's
	// files without a mount.
	ProcessesShared Reason = "ProcessNamespaceShared"
)

// Uncapturable is why a pod cannot be captured.
type Uncapturable struct {
	Reason Reason
	Detail string
}

func (u *Uncapturable) Error() string { return string(u.Reason) + ": " + u.Detail }

// Capturable checks the four conditions under which a pod can be captured, in the order 0003 lists them. It returns
// nil when all hold, an *Uncapturable for the first that fails, and another error when the named container runs no
// engine that ModelWarm knows.
func Capturable(pod *corev1.Pod, container string) error {
	c, _, err := engineContainer(pod, container)
	if err != nil {
		return err
	}
	if !pinned(c.Image) {
		return &Uncapturable{ImageNotPinned, fmt.Sprintf("image %q of container %s holds no sha256 digest", c.Image, c.Name)}
	}
	if c.ReadinessProbe == nil {
		return &Uncapturable{NoReadinessProbe, "container " + c.Name + " has no readinessProbe"}
	}
	if other := sharer(pod, c.Name); other != "" {
		return &Uncapturable{VolumeShared, other + " mounts the compile cache volume too"}
	}
	if pod.Spec.HostPID {
		return &Uncapturable{ProcessesShared, "the pod sets hostPID"}
	}
	if ptr.Deref(pod.Spec.ShareProcessNamespace, false) {
		return &Uncapturable{ProcessesShared, "the pod sets shareProcessNamespace"}
	}
	return nil
}

func pinned(image string) bool {
	_, digest, ok := strings.Cut(image, "@")
	hexStr, sha := strings.CutPrefix(digest, "sha256:")
	_, err := manifest.NewDigest(manifest.SHA256, hexStr)
	return ok && sha && err == nil
}

// sharer names a container other than the engine that mounts the compile cache volume, or returns "".
func sharer(pod *corev1.Pod, engine string) string {
	compile := compileVolumes(pod)
	mounts := func(ms []corev1.VolumeMount) bool {
		return slices.ContainsFunc(ms, func(m corev1.VolumeMount) bool { return compile[m.Name] })
	}
	for _, c := range pod.Spec.InitContainers {
		if mounts(c.VolumeMounts) {
			return "init container " + c.Name
		}
	}
	for _, c := range pod.Spec.Containers {
		if c.Name != engine && mounts(c.VolumeMounts) {
			return "container " + c.Name
		}
	}
	for _, c := range pod.Spec.EphemeralContainers {
		if mounts(c.VolumeMounts) {
			return "ephemeral container " + c.Name
		}
	}
	return ""
}
