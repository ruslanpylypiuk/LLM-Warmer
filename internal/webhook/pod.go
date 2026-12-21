// Package webhook is the pod admission webhook. It turns one annotation, modelwarm.io/cache, into a read-only model
// volume and the scheduling hints that go with it, and, for a namespace that opted in, into a writable compile cache
// volume for the engine, with a readiness gate when the controller can capture it. It refuses pods that name a model
// their namespace may not use.
package webhook

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/compilekey"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/placement"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const (
	// Path is where the webhook server serves the handler.
	Path = "/mutate-pod"

	volumeName   = "modelwarm-model"
	modelPathEnv = "MODELWARM_MODEL_PATH"
	offlineEnv   = "HF_HUB_OFFLINE"

	compileVolumeName = "modelwarm-compile-cache"
	compileMountPath  = "/var/cache/modelwarm"
)

// compileEnv holds, for each engine, the variables that send its compile caches into the compile cache volume. The
// engine hashes none of them into its own cache key.
var compileEnv = map[string][]corev1.EnvVar{
	"vllm": {{Name: "VLLM_CACHE_ROOT", Value: compileMountPath + "/vllm"}, {Name: "TRITON_CACHE_DIR", Value: compileMountPath + "/triton"}},
}

// Pods is the admission handler.
type Pods struct {
	reader client.Reader
	// compileCache is the cluster's switch for the compile cache. Off, no pod gets a writable volume.
	compileCache bool
	requests     *prometheus.CounterVec
}

// The results of a request. An error is a failed lookup, which refuses the pod too, but not because of the pod.
const (
	resultAllowed = "allowed"
	resultDenied  = "denied"
	resultError   = "error"
)

// NewPods returns the handler with its counter registered on reg. reader is the controller's informer cache.
// compileCache turns the compile cache on for the cluster.
func NewPods(reader client.Reader, reg prometheus.Registerer, compileCache bool) *Pods {
	p := &Pods{reader: reader, compileCache: compileCache, requests: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
		Name: "modelwarm_webhook_requests_total",
		Help: "Pods the webhook was asked about, by result: allowed, denied, or error when it could not tell.",
	}, []string{"result"})}
	for _, r := range []string{resultAllowed, resultDenied, resultError} {
		p.requests.WithLabelValues(r)
	}
	return p
}

func (p *Pods) Default(ctx context.Context, pod *corev1.Pod) error {
	err := p.admit(ctx, pod)
	result := resultAllowed
	var status apierrors.APIStatus
	switch {
	case errors.As(err, &status):
		result = resultError
	case err != nil:
		result = resultDenied
	}
	p.requests.WithLabelValues(result).Inc()
	return err
}

// admit mutates an annotated pod, then checks every model volume the pod has, also the hand-written ones. The CSI
// driver repeats that check at mount time and is the one that cannot be bypassed; here it fails early and readably.
func (p *Pods) admit(ctx context.Context, pod *corev1.Pod) error {
	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return apierrors.NewInternalError(err)
	}
	// A pod created by a controller may leave its own namespace empty.
	ns := req.Namespace
	if name, ok := pod.Annotations[v1alpha1.CacheAnnotation]; ok {
		if name == "" {
			return fmt.Errorf("annotation %s is empty; it names a ModelCache", v1alpha1.CacheAnnotation)
		}
		var cache v1alpha1.ModelCache
		if err := p.reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &cache); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("namespace %s has no ModelCache %q, which annotation %s names", ns, name, v1alpha1.CacheAnnotation)
			}
			return apierrors.NewInternalError(err)
		}
		if err := mutate(pod, &cache, p.compileCache); err != nil {
			return err
		}
	}
	if err := checkVolumes(pod); err != nil {
		return err
	}
	// The controller lists and watches pods through the label, which mutate sets with the gate.
	if _, ok := pod.Labels[v1alpha1.RevisionLabel]; !ok && slices.ContainsFunc(pod.Spec.ReadinessGates, isCompileGate) {
		return fmt.Errorf("the pod has the readiness gate %s and no label %s; without the label the controller never opens the gate",
			v1alpha1.CompileCacheGate, v1alpha1.RevisionLabel)
	}
	for _, v := range pod.Spec.Volumes {
		if !isModelVolume(v) {
			continue
		}
		if err := p.authorize(ctx, ns, v); err != nil {
			return err
		}
		if !ptr.Deref(v.CSI.ReadOnly, false) {
			if err := p.authorizeWrite(ctx, ns, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkVolumes refuses the model volumes that the CSI driver refuses at mount whatever the cluster holds. A pod with
// one would wait in ContainerCreating for good, and with two writable ones the driver would make the first volume for it.
func checkVolumes(pod *corev1.Pod) error {
	var names []string
	for _, v := range pod.Spec.Volumes {
		if !isModelVolume(v) {
			continue
		}
		rev := v.CSI.VolumeAttributes[v1alpha1.CSIRevisionAttribute]
		if _, err := manifest.ParseRevisionName(rev); err != nil {
			return fmt.Errorf("volume %s: volume attribute %q: %w", v.Name, v1alpha1.CSIRevisionAttribute, err)
		}
		if ptr.Deref(v.CSI.ReadOnly, false) {
			continue
		}
		if _, err := compilekey.VolumeKey(v.CSI.VolumeAttributes); err != nil {
			return fmt.Errorf("volume %s: %w", v.Name, err)
		}
		names = append(names, v.Name)
	}
	if len(names) > 1 {
		return fmt.Errorf("volumes %s and %s are read-write, and a pod has at most one compile cache volume",
			strings.Join(names[:len(names)-1], ", "), names[len(names)-1])
	}
	return nil
}

func isModelVolume(v corev1.Volume) bool { return v.CSI != nil && v.CSI.Driver == v1alpha1.CSIDriver }

// authorize gives a revision that does not exist and one the namespace may not use the same answer.
func (p *Pods) authorize(ctx context.Context, ns string, v corev1.Volume) error {
	name := v.CSI.VolumeAttributes[v1alpha1.CSIRevisionAttribute]
	if name != "" {
		var rev v1alpha1.ModelRevision
		err := p.reader.Get(ctx, client.ObjectKey{Name: name}, &rev)
		if err == nil && slices.Contains(rev.Status.AuthorizedNamespaces, ns) {
			return nil
		}
		if client.IgnoreNotFound(err) != nil {
			return apierrors.NewInternalError(err)
		}
	}
	return fmt.Errorf("volume %s: namespace %s may not use model revision %q", v.Name, ns, name)
}

// authorizeWrite admits a writable volume only in a namespace that keeps compile caches of the volume's revision, and
// only while the cluster has the compile cache on.
func (p *Pods) authorizeWrite(ctx context.Context, ns string, v corev1.Volume) error {
	if !p.compileCache {
		return fmt.Errorf("volume %s is read-write, and the compile cache is off in this cluster", v.Name)
	}
	rev := v.CSI.VolumeAttributes[v1alpha1.CSIRevisionAttribute]
	var caches v1alpha1.ModelCacheList
	if err := p.reader.List(ctx, &caches, client.InNamespace(ns)); err != nil {
		return apierrors.NewInternalError(err)
	}
	if slices.ContainsFunc(caches.Items, func(c v1alpha1.ModelCache) bool {
		return c.Status.ResolvedRevision == rev && keepsCompileCaches(&c)
	}) {
		return nil
	}
	return fmt.Errorf("volume %s is read-write, and namespace %s has no ModelCache of revision %q with compileCache: Capture and CompileCache=True", v.Name, ns, rev)
}

// keepsCompileCaches reports whether c's pods may mount a compile cache volume: c asks for one, and placement listed
// its namespace in the revision's compileNamespaces, which the CSI driver checks at mount. A namespace placement left
// out would get pods that never start.
func keepsCompileCaches(c *v1alpha1.ModelCache) bool {
	return c.DeletionTimestamp.IsZero() && c.Spec.CompileCache == v1alpha1.CompileCacheCapture &&
		meta.IsStatusConditionTrue(c.Status.Conditions, placement.ConditionCompileCache)
}

// mutate gives pod the revision cache resolved to, and the compile cache volume when compileCache is on and the cache
// keeps compile caches. Doing it again, on a pod copied from a running one, changes nothing unless the cache moved on.
func mutate(pod *corev1.Pod, cache *v1alpha1.ModelCache, compileCache bool) error {
	rev := cache.Status.ResolvedRevision
	if rev == "" {
		why := "it was just created"
		if c := meta.FindStatusCondition(cache.Status.Conditions, modelcache.ConditionResolved); c != nil {
			why = c.Reason + ": " + c.Message
		}
		return fmt.Errorf("ModelCache %s has no resolved revision yet (%s)", cache.Name, why)
	}
	dir, err := mountPath(pod, cache.Name)
	if err != nil {
		return err
	}
	if err := requireNodes(pod, cache); err != nil {
		return err
	}
	preferReadyNodes(pod, rev)
	if err := addVolume(pod, rev); err != nil {
		return err
	}
	// Not the init containers: sidecars such as a service mesh proxy are injected there.
	for i := range pod.Spec.Containers {
		if err := addMount(&pod.Spec.Containers[i], dir); err != nil {
			return err
		}
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[v1alpha1.RevisionLabel] = rev
	// A pod copied from a running one carries that one's breakdown.
	delete(pod.Annotations, v1alpha1.ColdstartAnnotation)
	// Last, because the pod key covers the model mount and the variables above.
	return setCompileCache(pod, rev, compileCache && keepsCompileCaches(cache))
}

func mountPath(pod *corev1.Pod, cache string) (string, error) {
	p, ok := pod.Annotations[v1alpha1.MountPathAnnotation]
	if !ok {
		return "/models/" + cache, nil
	}
	clean := path.Clean(p)
	if !path.IsAbs(clean) || clean == "/" {
		return "", fmt.Errorf("annotation %s: %q is not an absolute path below /", v1alpha1.MountPathAnnotation, p)
	}
	return clean, nil
}

// requireNodes limits the pod to the nodes the cache is placed on. nodeSelector does that as a required nodeAffinity
// would, and adds to any affinity the pod has. The ready label is never required: an autoscaler cannot create a node
// that has it, so a pod that required it would wait forever.
func requireNodes(pod *corev1.Pod, cache *v1alpha1.ModelCache) error {
	for k, v := range cache.Spec.Placement.NodeSelector {
		if have, ok := pod.Spec.NodeSelector[k]; ok && have != v {
			return fmt.Errorf("the pod's nodeSelector has %s=%s, but ModelCache %s is placed on nodes with %s=%s", k, have, cache.Name, k, v)
		}
		if pod.Spec.NodeSelector == nil {
			pod.Spec.NodeSelector = map[string]string{}
		}
		pod.Spec.NodeSelector[k] = v
	}
	return nil
}

func preferReadyNodes(pod *corev1.Pod, rev string) {
	term := corev1.PreferredSchedulingTerm{Weight: 100, Preference: corev1.NodeSelectorTerm{
		MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key: placement.LabelPrefix + rev, Operator: corev1.NodeSelectorOpIn, Values: []string{placement.LabelValue},
		}},
	}}
	if pod.Spec.Affinity == nil {
		pod.Spec.Affinity = &corev1.Affinity{}
	}
	if pod.Spec.Affinity.NodeAffinity == nil {
		pod.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	na := pod.Spec.Affinity.NodeAffinity
	if !slices.ContainsFunc(na.PreferredDuringSchedulingIgnoredDuringExecution, func(t corev1.PreferredSchedulingTerm) bool {
		return equality.Semantic.DeepEqual(t, term)
	}) {
		na.PreferredDuringSchedulingIgnoredDuringExecution = append(na.PreferredDuringSchedulingIgnoredDuringExecution, term)
	}
}

func addVolume(pod *corev1.Pod, rev string) error {
	vol := corev1.Volume{Name: volumeName, VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
		Driver: v1alpha1.CSIDriver, ReadOnly: ptr.To(true), VolumeAttributes: map[string]string{v1alpha1.CSIRevisionAttribute: rev},
	}}}
	i := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == volumeName })
	switch {
	case i < 0:
		pod.Spec.Volumes = append(pod.Spec.Volumes, vol)
	case isModelVolume(pod.Spec.Volumes[i]):
		pod.Spec.Volumes[i] = vol
	default:
		return errors.New("the pod already has a volume named " + volumeName + ", which is reserved for the model")
	}
	return nil
}

func addMount(c *corev1.Container, dir string) error {
	mount := corev1.VolumeMount{Name: volumeName, MountPath: dir, ReadOnly: true}
	mounts := slices.DeleteFunc(slices.Clone(c.VolumeMounts), func(m corev1.VolumeMount) bool { return m.Name == volumeName })
	for _, m := range mounts {
		if path.Clean(m.MountPath) == dir {
			return fmt.Errorf("container %s already mounts volume %s at %s; set annotation %s to another path", c.Name, m.Name, dir, v1alpha1.MountPathAnnotation)
		}
	}
	c.VolumeMounts = append(mounts, mount)

	// First in the list, so the container's other variables can refer to them.
	c.Env = slices.DeleteFunc(slices.Clone(c.Env), func(e corev1.EnvVar) bool { return e.Name == modelPathEnv })
	if !slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == offlineEnv }) {
		c.Env = slices.Insert(c.Env, 0, corev1.EnvVar{Name: offlineEnv, Value: "1"})
	}
	c.Env = slices.Insert(c.Env, 0, corev1.EnvVar{Name: modelPathEnv, Value: dir})
	return nil
}

// setCompileCache gives the engine container the compile cache volume, its mount and the engine's variables when want
// holds, and takes away what an earlier admission gave the pod otherwise. A container that sets one of the variables
// itself gets nothing, since the engine would then write elsewhere. The variables keep their place, so one that another
// webhook added after them can still refer to them. A pod that gets the volume and can be captured also gets the
// readiness gate, which the controller opens once the agent has captured the volume or after a timeout.
func setCompileCache(pod *corev1.Pod, rev string, want bool) error {
	vi := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == compileVolumeName })
	if vi >= 0 && !isModelVolume(pod.Spec.Volumes[vi]) {
		return errors.New("the pod already has a volume named " + compileVolumeName + ", which is reserved for the compile cache")
	}
	var engine string
	var env []corev1.EnvVar
	if want {
		engine, env = compileTarget(pod)
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		n := len(c.VolumeMounts)
		if c.VolumeMounts = slices.DeleteFunc(c.VolumeMounts, isCompileMount); len(c.VolumeMounts) < n && c.Name != engine {
			c.Env = slices.DeleteFunc(c.Env, isCompileEnv)
		}
	}
	if engine == "" {
		if vi >= 0 {
			pod.Spec.Volumes = slices.Delete(pod.Spec.Volumes, vi, vi+1)
		}
		setGate(pod, false)
		return nil
	}

	c := &pod.Spec.Containers[slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == engine })]
	for _, m := range c.VolumeMounts {
		if path.Clean(m.MountPath) == compileMountPath {
			return fmt.Errorf("container %s already mounts volume %s at %s, where the compile cache goes", c.Name, m.Name, compileMountPath)
		}
	}
	// Last, as addMount puts the model's, so a second admission gives the same order.
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: compileVolumeName, MountPath: compileMountPath})
	for _, e := range env {
		if !slices.ContainsFunc(c.Env, func(have corev1.EnvVar) bool { return have.Name == e.Name }) {
			c.Env = append(c.Env, e)
		}
	}

	// The key leaves out every volume with the attribute, whatever its value, so the value can go in after.
	attrs := map[string]string{v1alpha1.CSIRevisionAttribute: rev, compilekey.Attribute: ""}
	vol := corev1.Volume{Name: compileVolumeName, VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{
		Driver: v1alpha1.CSIDriver, ReadOnly: ptr.To(false), VolumeAttributes: attrs,
	}}}
	if vi >= 0 {
		pod.Spec.Volumes[vi] = vol
	} else {
		pod.Spec.Volumes = append(pod.Spec.Volumes, vol)
	}
	key, err := compilekey.PodKey(pod, engine)
	if err != nil {
		return err
	}
	attrs[compilekey.Attribute] = key.String()
	// The controller checks the same conditions on the stored pod. One that fails them is never captured, and the
	// controller records it as skipped, with the reason, when its containers are ready.
	setGate(pod, compilekey.Capturable(pod, engine) == nil)
	return nil
}

// setGate gives pod the compile cache readiness gate, or takes it away. A gate the pod has keeps its place, so a
// second admission changes nothing.
func setGate(pod *corev1.Pod, want bool) {
	has := slices.ContainsFunc(pod.Spec.ReadinessGates, isCompileGate)
	switch {
	case want && !has:
		pod.Spec.ReadinessGates = append(pod.Spec.ReadinessGates, corev1.PodReadinessGate{ConditionType: v1alpha1.CompileCacheGate})
	case !want && has:
		pod.Spec.ReadinessGates = slices.DeleteFunc(pod.Spec.ReadinessGates, isCompileGate)
	}
}

func isCompileGate(g corev1.PodReadinessGate) bool {
	return g.ConditionType == v1alpha1.CompileCacheGate
}

// compileTarget names the engine container and the variables it gets. It returns "" when no container runs an engine
// that ModelWarm knows, or when the engine container sets one of the variables to a value of its own.
func compileTarget(pod *corev1.Pod) (string, []corev1.EnvVar) {
	name, engine := coldstart.PickEngine(pod, "")
	if engine == nil || compileEnv[engine.Name()] == nil {
		return "", nil
	}
	env := compileEnv[engine.Name()]
	c := pod.Spec.Containers[slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == name })]
	if slices.ContainsFunc(c.Env, func(have corev1.EnvVar) bool {
		return !isCompileEnv(have) && slices.ContainsFunc(env, func(e corev1.EnvVar) bool { return e.Name == have.Name })
	}) {
		return "", nil
	}
	return name, env
}

func isCompileMount(m corev1.VolumeMount) bool { return m.Name == compileVolumeName }

// isCompileEnv reports whether e is one of the variables the webhook sets for an engine, with the webhook's value.
func isCompileEnv(e corev1.EnvVar) bool {
	for _, vars := range compileEnv {
		if slices.ContainsFunc(vars, func(v corev1.EnvVar) bool { return v.Name == e.Name && v.Value == e.Value && e.ValueFrom == nil }) {
			return true
		}
	}
	return false
}
