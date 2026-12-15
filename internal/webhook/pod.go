// Package webhook is the pod admission webhook. It turns one annotation, modelwarm.io/cache, into a read-only model
// volume and the scheduling hints that go with it, and refuses pods that name a model their namespace may not use.
package webhook

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"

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
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/modelcache"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/controller/placement"
)

const (
	// Path is where the webhook server serves the handler.
	Path = "/mutate-pod"

	volumeName   = "modelwarm-model"
	modelPathEnv = "MODELWARM_MODEL_PATH"
	offlineEnv   = "HF_HUB_OFFLINE"
)

// Pods is the admission handler.
type Pods struct {
	reader   client.Reader
	requests *prometheus.CounterVec
}

// The results of a request. An error is a failed lookup, which refuses the pod too, but not because of the pod.
const (
	resultAllowed = "allowed"
	resultDenied  = "denied"
	resultError   = "error"
)

// NewPods returns the handler with its counter registered on reg. reader is the controller's informer cache.
func NewPods(reader client.Reader, reg prometheus.Registerer) *Pods {
	p := &Pods{reader: reader, requests: promauto.With(reg).NewCounterVec(prometheus.CounterOpts{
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
		if err := mutate(pod, &cache); err != nil {
			return err
		}
	}
	for _, v := range pod.Spec.Volumes {
		if !isModelVolume(v) {
			continue
		}
		if err := p.authorize(ctx, ns, v); err != nil {
			return err
		}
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

// mutate gives pod the revision cache resolved to. Doing it again, on a pod copied from a running one, changes nothing
// unless the cache moved on.
func mutate(pod *corev1.Pod, cache *v1alpha1.ModelCache) error {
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
	return nil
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
