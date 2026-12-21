// Package compilekey is the pure core of the compile cache that docs/decisions/0003-compile-cache.md decides: the pod
// key that picks a pod's tree, the four conditions a pod must meet to be captured, and the name of a tree. It reads
// only what it is given, so the webhook at admission and the controller at capture compute one key from one pod.
package compilekey

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// Attribute is the volume attribute that holds a pod's Key. A volume of the modelwarm.io driver that has it is the
// pod's compile cache volume.
const Attribute = "compileKey"

// schema is hashed into every Key. Raise it when the hashed document changes, so that no new key equals an old one.
const schema = 1

// Key is a pod key, sha256 over the engine container's spec. The zero Key is no pod's key.
type Key struct{ sum [sha256.Size]byte }

// String gives "sha256:<64 hex>", the form of the volume attribute and of NodeCache's podKey.
func (k Key) String() string { return "sha256:" + hex.EncodeToString(k.sum[:]) }

// ParseKey reads the form String gives. Anyone can write the volume attribute by hand, so the agent parses it here.
func ParseKey(s string) (Key, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(s, "sha256:"))
	if err == nil && len(b) == sha256.Size {
		var k Key
		copy(k.sum[:], b)
		if k.String() == s {
			return k, nil
		}
	}
	return Key{}, fmt.Errorf("compilekey: %q is not a pod key, which is sha256:<64 lowercase hex>", s)
}

// VolumeKey returns the Key in the attributes of a writable model volume, which only a compile cache volume may be.
// The webhook refuses at admission what the agent refuses at mount, with the same words.
func VolumeKey(attributes map[string]string) (Key, error) {
	s, ok := attributes[Attribute]
	if !ok {
		return Key{}, fmt.Errorf("model volumes are read-only: set readOnly: true on the csi volume, or the %q attribute on a compile cache volume", Attribute)
	}
	k, err := ParseKey(s)
	if err != nil {
		return Key{}, fmt.Errorf("volume attribute %q: %w", Attribute, err)
	}
	return k, nil
}

// document is what a Key hashes. Mounts carry the definition of their volume in place of its name, because the
// ServiceAccount admission plugin names the token volume kube-api-access-<random> in each pod.
type document struct {
	Schema     int                                       `json:"schema"`
	Engine     string                                    `json:"engine"`
	Image      string                                    `json:"image"`
	Command    []string                                  `json:"command,omitempty"`
	Args       []string                                  `json:"args,omitempty"`
	WorkingDir string                                    `json:"workingDir,omitempty"`
	Env        []corev1.EnvVar                           `json:"env,omitempty"`
	EnvFrom    []corev1.EnvFromSource                    `json:"envFrom,omitempty"`
	Mounts     []mount                                   `json:"mounts,omitempty"`
	Extended   map[corev1.ResourceName]resource.Quantity `json:"extendedResources,omitempty"`
}

type mount struct {
	corev1.VolumeMount
	Volume *corev1.VolumeSource `json:"volume"`
}

// PodKey returns the key of pod, whose engine runs in the named container. An empty name picks the engine container
// as coldstart.PickEngine does.
//
// The key holds a schema version, the engine's name, and the container's image, command, args, workingDir, env,
// envFrom, volume mounts with the definitions of their volumes, and limits for extended resources such as
// nvidia.com/gpu or a MIG profile. A variable or a volume that refers to a ConfigMap, a Secret or a field of the pod
// counts by that reference, never by the value behind it. Left out are CPU and memory, which an autoscaler changes per
// pod and which do not reach the compiler, the names of volumes, and the compile cache volume, which holds the key.
func PodKey(pod *corev1.Pod, container string) (Key, error) {
	c, engine, err := engineContainer(pod, container)
	if err != nil {
		return Key{}, err
	}
	doc := document{
		Schema: schema, Engine: engine, Image: c.Image, Command: c.Command, Args: c.Args, WorkingDir: c.WorkingDir,
		Env: c.Env, EnvFrom: c.EnvFrom,
	}
	compile := compileVolumes(pod)
	for _, m := range c.VolumeMounts {
		if compile[m.Name] {
			continue
		}
		var src *corev1.VolumeSource
		if i := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == m.Name }); i >= 0 {
			src = &pod.Spec.Volumes[i].VolumeSource
		}
		m.Name = ""
		doc.Mounts = append(doc.Mounts, mount{m, src})
	}
	slices.SortFunc(doc.Mounts, func(a, b mount) int { return strings.Compare(a.MountPath, b.MountPath) })
	for name, q := range c.Resources.Limits {
		if extended(name) {
			if doc.Extended == nil {
				doc.Extended = map[corev1.ResourceName]resource.Quantity{}
			}
			doc.Extended[name] = q
		}
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return Key{}, fmt.Errorf("compilekey: %w", err)
	}
	return Key{sha256.Sum256(b)}, nil
}

func engineContainer(pod *corev1.Pod, name string) (*corev1.Container, string, error) {
	name, e := coldstart.PickEngine(pod, name)
	if e == nil {
		return nil, "", fmt.Errorf("compilekey: container %q runs no engine that ModelWarm knows", name)
	}
	i := slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == name })
	return &pod.Spec.Containers[i], e.Name(), nil
}

// Volume returns the pod's compile cache volume, the first writable volume of the modelwarm.io driver with the
// Attribute, or nil. The webhook and the driver take a read-only one for a model volume, whatever its attributes.
func Volume(pod *corev1.Pod) *corev1.Volume {
	for i, v := range pod.Spec.Volumes {
		if isCompileVolume(v) {
			return &pod.Spec.Volumes[i]
		}
	}
	return nil
}

func isCompileVolume(v corev1.Volume) bool {
	if v.CSI == nil || v.CSI.Driver != v1alpha1.CSIDriver || ptr.Deref(v.CSI.ReadOnly, false) {
		return false
	}
	_, ok := v.CSI.VolumeAttributes[Attribute]
	return ok
}

func compileVolumes(pod *corev1.Pod) map[string]bool {
	names := map[string]bool{}
	for _, v := range pod.Spec.Volumes {
		if isCompileVolume(v) {
			names[v.Name] = true
		}
	}
	return names
}

// extended reports whether name is an extended resource: one with a domain other than kubernetes.io. CPU, memory,
// ephemeral-storage and hugepages are not.
func extended(name corev1.ResourceName) bool {
	return strings.Contains(string(name), "/") && !strings.Contains(string(name), corev1.ResourceDefaultNamespacePrefix)
}

// NodeClass is the node's part of a tree's name, as its agent reports it in NodeCache.status.gpu.
type NodeClass struct {
	// GPUModels are the models of the node's GPUs, such as "NVIDIA A10G". Their order and repeats do not matter.
	GPUModels []string
	// DriverMajor is the NVIDIA driver's major version, "570" for 570.86.15.
	DriverMajor string
}

// NodeClassOf is the class that status.gpu reports. A node without an NVIDIA driver has no gpu, and the zero class.
func NodeClassOf(gpu *v1alpha1.NodeGPU) NodeClass {
	if gpu == nil {
		return NodeClass{}
	}
	return NodeClass{GPUModels: gpu.Models, DriverMajor: gpu.DriverMajor}
}

// Tree is what a tree's name hashes. The engine is in it through the Key.
type Tree struct {
	Namespace      string
	ServiceAccount string
	// Revision is the ModelRevision that the compile cache volume names.
	Revision string
	Key      Key
	Node     NodeClass
	// Manifest is the digest of the tree's file list.
	Manifest manifest.Digest
}

// Name returns the tree's name, cc-<32 hex>. The agent computes it again at mount from the kubelet's namespace and
// service account, the volume's attributes, its own node class and the entry's digest, and copies a tree only under
// the name it computed. An entry that lies about any of them names a tree that does not exist.
func (t Tree) Name() string {
	b, _ := json.Marshal(struct {
		Namespace      string   `json:"namespace"`
		ServiceAccount string   `json:"serviceAccount"`
		Revision       string   `json:"revision"`
		Key            string   `json:"podKey"`
		GPUModels      []string `json:"gpuModels"`
		DriverMajor    string   `json:"driverMajor"`
		Manifest       string   `json:"manifestDigest"`
	}{
		t.Namespace, t.ServiceAccount, t.Revision, t.Key.String(),
		slices.Compact(slices.Sorted(slices.Values(t.Node.GPUModels))), t.Node.DriverMajor, t.Manifest.String(),
	})
	sum := sha256.Sum256(b)
	return "cc-" + hex.EncodeToString(sum[:16])
}
