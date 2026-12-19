package mirror

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
)

// Config is how the reconciler runs. Mirroring is on only when Location names a bucket, and the rest of the fields
// then say how mirror Jobs run.
type Config struct {
	Location s3.Location
	// Namespace holds the Jobs and the token Secrets they read: the controller's own.
	Namespace string
	// NodeNamespace holds the token Secrets that nodes read when the controller does not mirror. Agents may create pods
	// and read Secrets there, so it holds nothing else.
	NodeNamespace string
	// Image is a controller image. The Job runs its "mirror" subcommand.
	Image string
	// ServiceAccount may read ModelRevisions, and on EKS carries the IAM role that may write the bucket.
	ServiceAccount string
	HFEndpoint     string
	NodeSelector   map[string]string
	Tolerations    []corev1.Toleration
}

// Mirroring reports whether the controller copies revisions into the regional mirror for nodes to read.
func (c Config) Mirroring() bool { return c.Location.Bucket != "" }

// tokenNamespaces returns where a revision's token copy lives, next to what reads it: the Jobs when the controller
// mirrors, the nodes otherwise. A copy in the other namespace is stale, left by a mode switch or by an older
// controller that kept the nodes' copies in its own namespace.
func (c Config) tokenNamespaces() (home, stale string) {
	if c.Mirroring() {
		return c.Namespace, c.NodeNamespace
	}
	return c.NodeNamespace, c.Namespace
}

const (
	LabelRevision = "modelwarm.io/revision"
	TokenKey      = v1alpha1.CredentialsKey
	tokenDir      = "/var/run/secrets/modelwarm/hf"

	jobBackoffLimit = 3
	// jobDeadline bounds a Job that hangs on the origin. 140 GB at 100 MB/s takes 23 minutes.
	jobDeadline = 6 * time.Hour
	// jobTTL keeps a finished Job, and the logs of its pods, past RetryInterval.
	jobTTL = time.Hour
)

var jobLabels = map[string]string{"app.kubernetes.io/name": "modelwarm-mirror", "app.kubernetes.io/part-of": "modelwarm"}

// JobSelector matches every mirror Job, so the controller caches only those.
func JobSelector() labels.Selector { return labels.SelectorFromSet(jobLabels) }

// JobName is the mirror Job of a revision. A Job name must fit a label value, 63 characters, so a long revision
// name is hashed.
func JobName(rev string) string {
	const prefix = "mw-mirror-"
	if len(prefix)+len(rev) <= 63 {
		return prefix + rev
	}
	sum := sha256.Sum256([]byte(rev))
	return prefix + hex.EncodeToString(sum[:8])
}

// TokenSecretName is the Secret that holds the revision's origin token: in Config.Namespace for its mirror Job, or in
// Config.NodeNamespace for the nodes when the controller does not mirror.
func TokenSecretName(rev string) string { return "mw-cred-" + rev }

// ownedBy makes the revision own a namespaced object, so deleting the revision deletes it. A
// namespaced object may have a cluster-scoped owner. blockOwnerDeletion stays unset, which needs no finalizer rights.
func ownedBy(rev *v1alpha1.ModelRevision) []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: v1alpha1.GroupVersion.String(),
		Kind:       "ModelRevision",
		Name:       rev.Name,
		UID:        rev.UID,
		Controller: ptr.To(true),
	}}
}

func objectMeta(cfg Config, name string, rev *v1alpha1.ModelRevision) metav1.ObjectMeta {
	l := map[string]string{LabelRevision: rev.Name}
	for k, v := range jobLabels {
		l[k] = v
	}
	return metav1.ObjectMeta{Name: name, Namespace: cfg.Namespace, Labels: l, OwnerReferences: ownedBy(rev)}
}

func jobFor(cfg Config, rev *v1alpha1.ModelRevision, withToken bool) *batchv1.Job {
	om := objectMeta(cfg, JobName(rev.Name), rev)
	args := []string{
		"mirror",
		"--revision=" + rev.Name,
		"--bucket=" + cfg.Location.Bucket,
		"--prefix=" + cfg.Location.Prefix,
		"--hf-endpoint=" + cfg.HFEndpoint,
	}
	var volumes []corev1.Volume
	var mounts []corev1.VolumeMount
	if withToken {
		args = append(args, "--token-file="+tokenDir+"/"+TokenKey)
		volumes = []corev1.Volume{{Name: "hf-token", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: TokenSecretName(rev.Name)},
		}}}
		mounts = []corev1.VolumeMount{{Name: "hf-token", MountPath: tokenDir, ReadOnly: true}}
	}
	return &batchv1.Job{
		ObjectMeta: om,
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](jobBackoffLimit),
			ActiveDeadlineSeconds:   ptr.To(int64(jobDeadline.Seconds())),
			TTLSecondsAfterFinished: ptr.To(int32(jobTTL.Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: om.Labels},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: cfg.ServiceAccount,
					NodeSelector:       cfg.NodeSelector,
					Tolerations:        cfg.Tolerations,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr.To(true),
						RunAsUser:      ptr.To[int64](65532),
						RunAsGroup:     ptr.To[int64](65532),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  "mirror",
						Image: cfg.Image,
						Args:  args,
						// Part buffers take 128 MiB (8 x 16 MiB). The limit leaves room for the HTTP stacks.
						Env: []corev1.EnvVar{{Name: "GOMEMLIMIT", Value: "400MiB"}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
						},
						VolumeMounts:             mounts,
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false),
							ReadOnlyRootFilesystem:   ptr.To(true),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
					Volumes: volumes,
				},
			},
		},
	}
}

func tokenSecret(cfg Config, rev *v1alpha1.ModelRevision, token []byte) *corev1.Secret {
	om := objectMeta(cfg, TokenSecretName(rev.Name), rev)
	om.Namespace, _ = cfg.tokenNamespaces()
	return &corev1.Secret{
		ObjectMeta: om,
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{TokenKey: token},
	}
}
