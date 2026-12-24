package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelCache is a tenant's request to keep one model warm on a set of nodes. The user writes spec, the controller writes status.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=mc
// +kubebuilder:printcolumn:name="Revision",type=string,JSONPath=`.status.resolvedRevision`
// +kubebuilder:printcolumn:name="Desired",type=integer,JSONPath=`.status.nodes.desired`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.nodes.ready`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ModelCache struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   ModelCacheSpec   `json:"spec"`
	Status ModelCacheStatus `json:"status,omitempty"`
}

type ModelCacheSpec struct {
	// +required
	Source ModelSource `json:"source"`

	// +kubebuilder:default=Pin
	RevisionPolicy RevisionPolicy `json:"revisionPolicy,omitempty"`

	// +required
	Placement Placement `json:"placement"`

	// +kubebuilder:default=Prefetch
	Strategy Strategy `json:"strategy,omitempty"`

	// +kubebuilder:default={}
	Rollout Rollout `json:"rollout,omitempty"`

	// +kubebuilder:default={}
	Integrity Integrity `json:"integrity,omitempty"`

	// +kubebuilder:default=OnMount
	Warm WarmPolicy `json:"warm,omitempty"`

	// +kubebuilder:default=None
	CompileCache CompileCachePolicy `json:"compileCache,omitempty"`

	// Images are the container images of the cache's pods, which each node that holds the model pulls while it fetches
	// the model, so that a new node has them before a pod needs them. Each is pinned by digest.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=2
	Images []ImageRef `json:"images,omitempty"`
}

// ImageRef is a container image reference pinned by digest: a name, an optional tag, then @sha256: and 64 lowercase
// hex digits, as docker.io/vllm/vllm-openai:v0.11.0@sha256:<64 hex>.
// +kubebuilder:validation:MaxLength=255
// +kubebuilder:validation:XValidation:rule="self.matches('^[a-zA-Z0-9][a-zA-Z0-9_./:-]*@sha256:[0-9a-f]{64}$')",message="an image must be pinned by digest: a name, an optional :tag, then @sha256: and 64 lowercase hex digits"
type ImageRef string

// ModelSource names where the model comes from. Exactly one member is set.
// +kubebuilder:validation:XValidation:rule="[has(self.huggingFace)].filter(x, x).size() == 1",message="exactly one source must be set"
type ModelSource struct {
	// +optional
	HuggingFace *HuggingFaceSource `json:"huggingFace,omitempty"`
}

// HuggingFaceSource is a repo, a revision in it, and the files to take from it. Those three cannot change once the
// cache exists, because the cache keeps the commit it first resolved to. The token can, so that it can be rotated.
// +kubebuilder:validation:XValidation:rule="has(self.include) == has(oldSelf.include) && (!has(self.include) || self.include == oldSelf.include)",message="include is immutable"
type HuggingFaceSource struct {
	// Repo is the Hugging Face repo id, owner/name.
	// +required
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="repo is immutable"
	Repo string `json:"repo"`

	// Revision is a branch, tag, or commit, resolved to a commit once under the Pin policy.
	// +kubebuilder:default=main
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="revision is immutable"
	Revision string `json:"revision,omitempty"`

	// Include lists glob patterns of repo paths to fetch. Empty means every file. A pattern holds no line break.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=255
	// +kubebuilder:validation:items:Pattern=`^[^\r\n]*$`
	Include []string `json:"include,omitempty"`

	// TokenSecretRef points at a Secret in this namespace holding a Hugging Face token.
	// +optional
	TokenSecretRef *SecretKeyRef `json:"tokenSecretRef,omitempty"`
}

type SecretKeyRef struct {
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// RevisionPolicy says when the source revision is resolved. Pin resolves it once.
// +kubebuilder:validation:Enum=Pin
type RevisionPolicy string

const RevisionPolicyPin RevisionPolicy = "Pin"

type Placement struct {
	// NodeSelector picks the nodes that hold the model, by node label.
	// +required
	NodeSelector map[string]string `json:"nodeSelector"`
}

// Strategy says when files reach a node. Prefetch fetches them before any pod asks.
// +kubebuilder:validation:Enum=Prefetch
type Strategy string

const StrategyPrefetch Strategy = "Prefetch"

type Rollout struct {
	// MaxConcurrentNodes caps how many nodes fetch this model at once.
	// +kubebuilder:default=4
	// +kubebuilder:validation:Minimum=1
	MaxConcurrentNodes int32 `json:"maxConcurrentNodes,omitempty"`
}

type Integrity struct {
	// +kubebuilder:default=Checksum
	Verify VerifyMode `json:"verify,omitempty"`
}

// VerifyMode says how fetched files are checked. Checksum compares each file with its manifest digest.
// +kubebuilder:validation:Enum=Checksum
type VerifyMode string

const VerifyChecksum VerifyMode = "Checksum"

// WarmPolicy says whether the files are read into node RAM. OnMount reads them when a pod mounts the model.
// +kubebuilder:validation:Enum=None;OnMount
type WarmPolicy string

const (
	WarmNone    WarmPolicy = "None"
	WarmOnMount WarmPolicy = "OnMount"
)

// CompileCachePolicy says whether the namespace's pods keep the engine's compile cache between starts. Capture gives
// each pod a private writable volume, seeded with a tree that an earlier pod of the same namespace, service account
// and key left on that node.
// +kubebuilder:validation:Enum=None;Capture
type CompileCachePolicy string

const (
	CompileCacheNone    CompileCachePolicy = "None"
	CompileCacheCapture CompileCachePolicy = "Capture"
)

type ModelCacheStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// ResolvedRevision is the name of the ModelRevision this cache uses.
	// +optional
	ResolvedRevision string `json:"resolvedRevision,omitempty"`
	// Commit is the source commit the revision was resolved to.
	// +optional
	Commit string `json:"commit,omitempty"`
	// +optional
	TotalBytes int64 `json:"totalBytes,omitempty"`
	// +optional
	Nodes NodeCounts `json:"nodes,omitempty"`
	// ReadyAt is when the Ready condition first turned True. It stays when the condition later changes.
	// +optional
	ReadyAt *metav1.Time `json:"readyAt,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

type NodeCounts struct {
	Desired  int32 `json:"desired"`
	Ready    int32 `json:"ready"`
	Fetching int32 `json:"fetching"`
	Failed   int32 `json:"failed"`
	// NoRoom is the nodes the cache would target that cannot take its revision: they match the selector, could take
	// a revision, do not hold this one, and have no room for it above the disk reserve or already list 64 revisions.
	// They are not in Desired.
	// +optional
	NoRoom int32 `json:"noRoom,omitempty"`
	// Silent is the nodes the cache would count but for their agent: they match the selector, their kubelet is Ready,
	// they are not cordoned, and their agent wrote no status within 5 minutes of their NodeCache's creation, or has not
	// reported this revision within 5 minutes of its placement there. They are not in Desired, and unlike NoRoom they
	// do not keep the cache from Ready.
	// +optional
	Silent int32 `json:"silent,omitempty"`
}

// +kubebuilder:object:root=true
type ModelCacheList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelCache `json:"items"`
}
