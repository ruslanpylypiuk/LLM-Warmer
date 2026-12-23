package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// NodeCache is one node's model inventory, named after the node.
// The controller writes spec (the revisions the node should hold). Only that node's agent writes status.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=nc
// +kubebuilder:printcolumn:name="Free",type=integer,JSONPath=`.status.freeBytes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NodeCache struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NodeCacheSpec   `json:"spec,omitempty"`
	Status NodeCacheStatus `json:"status,omitempty"`
}

// PlacedAnnotationPrefix starts the annotation placement keeps on a NodeCache for each revision in its spec,
// placed.modelwarm.io/<revision>: when placement added the revision, in RFC 3339.
const PlacedAnnotationPrefix = "placed.modelwarm.io/"

type NodeCacheSpec struct {
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Revisions []NodeRevision `json:"revisions,omitempty"`
	// Captures asks the agent to store pods' compile cache volumes as trees, one request per pod that waits at its
	// readiness gate on this node.
	// +optional
	// +listType=map
	// +listMapKey=podUID
	// +kubebuilder:validation:MaxItems=16
	Captures []NodeCapture `json:"captures,omitempty"`
	// CompileCaches are the entries: the trees this node may hand out.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self.all(c, self.filter(d, d.__namespace__ == c.__namespace__).size() <= 8)",message="a namespace holds at most 8 compile caches on a node"
	// +kubebuilder:validation:XValidation:rule="self.all(c, self.exists_one(d, d.__namespace__ == c.__namespace__ && d.serviceAccount == c.serviceAccount && d.revision == c.revision && d.podKey == c.podKey))",message="a node lists at most one compile cache for a namespace, service account, revision and pod key"
	CompileCaches []NodeCompileCache `json:"compileCaches,omitempty"`
	// Images are the container images the agent pulls ahead: those of the caches that target the node, the earliest
	// cache first, up to MaxNodeImages. Placement writes them.
	// +optional
	// +listType=map
	// +listMapKey=ref
	// +kubebuilder:validation:MaxItems=8
	Images []NodeImage `json:"images,omitempty"`
}

// NodeImage is an image the node should hold.
type NodeImage struct {
	// +required
	Ref ImageRef `json:"ref"`
	// PlacedAt is when placement listed the image on this node. Placement keeps the node's warming taint for an image
	// the agent has not reported until 5 minutes after it.
	// +required
	PlacedAt metav1.Time `json:"placedAt"`
}

// The bounds on a NodeCache's compile cache and image fields. With them the largest NodeCache, 64 revisions each with
// MaxAuthorizedNamespaces namespaces, still fits in etcd's 1.5 MiB limit on an object.
const (
	// MaxNodeImages is the most images one node lists, and so the most it pulls ahead.
	MaxNodeImages = 8
	// MaxCompileNamespaces is the most namespaces that may opt in to the compile cache for one revision.
	MaxCompileNamespaces = 8
	// MaxCaptures is the most capture requests one node has open at once.
	MaxCaptures = 16
	// MaxCompileCaches is the most trees one node lists, and MaxCompileCachesPerNamespace the most of them one
	// namespace may hold.
	MaxCompileCaches             = 64
	MaxCompileCachesPerNamespace = 8
	// MaxCompileCacheFiles is the most files one tree may hold.
	MaxCompileCacheFiles = 4096
)

// NodeRevision is a revision this node should hold.
// +kubebuilder:validation:XValidation:rule="!has(self.compileNamespaces) || (has(self.authorizedNamespaces) && self.compileNamespaces.all(n, n in self.authorizedNamespaces))",message="every compileNamespaces entry must be in authorizedNamespaces"
type NodeRevision struct {
	// Name is the ModelRevision to hold.
	// +required
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Name string `json:"name"`
	// AuthorizedNamespaces may mount this revision. The CSI driver checks it at mount time. Placement copies it from
	// the revision's status, so it has the same bound, 128 (MaxAuthorizedNamespaces).
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	AuthorizedNamespaces []string `json:"authorizedNamespaces,omitempty"`
	// CompileNamespaces are the authorized namespaces whose ModelCache of this revision says compileCache: Capture.
	// Only their pods may mount a writable compile cache volume for the revision on this node.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	CompileNamespaces []string `json:"compileNamespaces,omitempty"`
	// Warm is OnMount when some ModelCache that placed the revision on this node asks for OnMount. The agent then
	// reads the files into the page cache when a pod mounts them.
	// +kubebuilder:default=OnMount
	Warm WarmPolicy `json:"warm,omitempty"`
	// Source is where the agent fetches the revision from: Origin, the model's own source, or Mirror, the regional
	// mirror in ModelRevision.status.mirror. Placement writes Mirror when the controller mirrors, and Origin otherwise.
	// +kubebuilder:default=Origin
	Source FetchSource `json:"source,omitempty"`
	// CredentialsSecret names the Secret, in the agent's namespace, whose "token" key the agent sends to the origin.
	// Empty sends none.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
}

// FetchSource is where a node fetches a revision from.
// +kubebuilder:validation:Enum=Origin;Mirror
type FetchSource string

const (
	SourceOrigin FetchSource = "Origin"
	SourceMirror FetchSource = "Mirror"
)

// CredentialsKey is the key of the token in a credentials Secret.
const CredentialsKey = "token"

// CompileKey is the part of a tree's key that a pod brings: the namespace and service account it runs as, the revision
// of its model, and the pod key of its engine container. The node brings the rest, its GPU models and driver major
// version (status.gpu).
type CompileKey struct {
	// +required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Namespace string `json:"namespace"`
	// +required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`
	ServiceAccount string `json:"serviceAccount"`
	// Revision is the ModelRevision the pod's model volume names.
	// +required
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Revision string `json:"revision"`
	// PodKey is the sha256 of the engine container's spec, as the controller computed it from the stored pod.
	// +required
	// +kubebuilder:validation:MaxLength=71
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	PodKey string `json:"podKey"`
}

// NodeCapture asks the node's agent to store one pod's compile cache volume as a tree. The agent refuses it unless the
// key is the one it recorded from the kubelet when it mounted the volume.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a capture request is immutable"
type NodeCapture struct {
	// PodUID is the uid of the pod whose volume the request names.
	// +required
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	PodUID types.UID `json:"podUID"`

	CompileKey `json:",inline"`
}

// NodeCompileCache is an entry: a tree on this node that the agent may copy into the volume of a pod with the same key.
// An entry never changes. A new capture is a new entry, with a new name.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a compile cache entry is immutable"
type NodeCompileCache struct {
	// Name is the tree's name: cc- and 32 hex digits of the hash of its key, this node's GPU models and driver major
	// version, and its manifest digest.
	// +required
	// +kubebuilder:validation:MaxLength=35
	// +kubebuilder:validation:Pattern=`^cc-[0-9a-f]{32}$`
	Name string `json:"name"`

	CompileKey `json:",inline"`

	// ManifestDigest is the sha256 of the tree's canonical file list.
	// +required
	// +kubebuilder:validation:MaxLength=71
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	ManifestDigest string `json:"manifestDigest"`
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4096
	Files int32 `json:"files"`
	// +required
	// +kubebuilder:validation:Minimum=1
	Bytes int64 `json:"bytes"`
	// +required
	CapturedFrom CaptureOrigin `json:"capturedFrom"`
}

// CaptureOrigin is the pod a tree was captured from, and when its entry was listed.
type CaptureOrigin struct {
	// Pod is the pod's name, in the entry's namespace.
	// +required
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`
	Pod string `json:"pod"`
	// +required
	At metav1.Time `json:"at"`
}

type NodeCacheStatus struct {
	// +optional
	CapacityBytes int64 `json:"capacityBytes,omitempty"`
	// +optional
	FreeBytes int64 `json:"freeBytes,omitempty"`
	// ReservedBytes is the space partial downloads hold beyond their fetched chunks: the agent preallocates each file
	// it starts fetching, so freeBytes already excludes it.
	// +optional
	ReservedBytes int64 `json:"reservedBytes,omitempty"`
	// +optional
	IO *NodeIO `json:"io,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=name
	Revisions []NodeRevisionStatus `json:"revisions,omitempty"`
	// GPU is the node's part of a compile cache's key. Absent on a node without an NVIDIA driver.
	// +optional
	GPU *NodeGPU `json:"gpu,omitempty"`
	// CompileCaches has one entry per spec.compileCaches entry.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	CompileCaches []NodeCompileCacheStatus `json:"compileCaches,omitempty"`
	// Captures has the agent's answer to each request in spec.captures.
	// +optional
	// +listType=map
	// +listMapKey=podUID
	// +kubebuilder:validation:MaxItems=16
	Captures []NodeCaptureStatus `json:"captures,omitempty"`
	// Images has the pull state of each spec.images entry.
	// +optional
	// +listType=map
	// +listMapKey=ref
	// +kubebuilder:validation:MaxItems=8
	Images []NodeImageStatus `json:"images,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NodeImageStatus is the agent's pull of one image, through a reader pod that mounts the image as a volume, so that
// the kubelet pulls it with the node's credentials.
// +kubebuilder:validation:XValidation:rule="self.phase == 'Present' || !has(self.pullSeconds)",message="only a Present image has pullSeconds"
// +kubebuilder:validation:XValidation:rule="self.phase != 'Failed' || has(self.message)",message="a Failed image has a message"
type NodeImageStatus struct {
	// +required
	Ref ImageRef `json:"ref"`
	// +required
	Phase ImagePhase `json:"phase"`
	// PullSeconds is how long the pull took, from the agent creating the reader until its container started.
	// +optional
	// +kubebuilder:validation:Minimum=0
	PullSeconds int32 `json:"pullSeconds,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=128
	Message string `json:"message,omitempty"`
}

// ImagePhase is where the pull of an image stands. Pulling: the agent created the reader, and its container has not
// started. Present: the reader's container started, which the kubelet does only once it has pulled the image. Failed:
// the reader ended before its container started, or its container had not started within the pull deadline, and the
// agent retries after a backoff.
// +kubebuilder:validation:Enum=Pulling;Present;Failed
type ImagePhase string

const (
	ImagePulling ImagePhase = "Pulling"
	ImagePresent ImagePhase = "Present"
	ImageFailed  ImagePhase = "Failed"
)

// The bounds on NodeCache.status.gpu. The agent checks what it read against them before it writes, because the API
// server refuses a status patch that breaks one, and with it every other field of the patch.
const (
	MaxGPUModels      = 8
	MaxGPUModelLength = 96
	// GPUModelPattern is printable ASCII with no space at either end.
	GPUModelPattern    = `^[!-~]([ -~]{0,94}[!-~])?$`
	DriverMajorPattern = `^[1-9][0-9]{0,3}$`
)

// NodeGPU is what the agent reads from /proc/driver/nvidia.
type NodeGPU struct {
	// Models is the sorted set of the node's GPU model names, such as "NVIDIA A10G".
	// +required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=96
	// +kubebuilder:validation:items:Pattern=`^[!-~]([ -~]{0,94}[!-~])?$`
	// +kubebuilder:validation:XValidation:rule="self.isSorted()",message="models must be sorted"
	Models []string `json:"models"`
	// DriverMajor is the driver's major version, 570 for driver 570.86.15.
	// +required
	// +kubebuilder:validation:MaxLength=4
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,3}$`
	DriverMajor string `json:"driverMajor"`
}

// NodeCompileCacheStatus says whether the tree of a spec.compileCaches entry is on disk.
// +kubebuilder:validation:XValidation:rule="self.phase == 'Ready' || !has(self.bytes)",message="only a Ready compile cache has bytes"
type NodeCompileCacheStatus struct {
	// +required
	// +kubebuilder:validation:MaxLength=35
	// +kubebuilder:validation:Pattern=`^cc-[0-9a-f]{32}$`
	Name string `json:"name"`
	// +required
	Phase TreePhase `json:"phase"`
	// Bytes is the size of the tree's files.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Bytes int64 `json:"bytes,omitempty"`
}

// TreePhase is Ready when the entry's tree is on disk with its completion marker and the entry's name is the one this
// node computes for it, and Missing otherwise.
// +kubebuilder:validation:Enum=Ready;Missing
type TreePhase string

const (
	TreeReady   TreePhase = "Ready"
	TreeMissing TreePhase = "Missing"
)

// NodeCaptureStatus is the agent's answer to a capture request. An answer never changes.
// A Done answer for a pod that started empty names the tree the agent stored. A Done answer for a pod that started
// from a tree counts the files the pod wrote that the tree did not hold: none is a hit, any is stale. A Refused or
// Failed answer says why.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a capture answer is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.name) == (self.phase == 'Done' && !has(self.seed))",message="a Done answer for a pod that started empty names its tree, and no other answer does"
// +kubebuilder:validation:XValidation:rule="has(self.name) == has(self.manifestDigest) && has(self.name) == has(self.files) && has(self.name) == has(self.bytes)",message="name, manifestDigest, files and bytes are set together"
// +kubebuilder:validation:XValidation:rule="has(self.message) == (self.phase != 'Done')",message="a Refused or Failed answer has a message, and a Done answer none"
// +kubebuilder:validation:XValidation:rule="self.phase == 'Done' || !has(self.newFiles)",message="only a Done answer counts new files"
type NodeCaptureStatus struct {
	// PodUID is the uid of the pod whose request this answers.
	// +required
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`
	PodUID types.UID `json:"podUID"`
	// +required
	Phase CapturePhase `json:"phase"`
	// Seed is the tree the agent copied into the pod's volume at mount. Empty when the pod started empty.
	// +optional
	// +kubebuilder:validation:MaxLength=35
	// +kubebuilder:validation:Pattern=`^cc-[0-9a-f]{32}$`
	Seed string `json:"seed,omitempty"`
	// NewFiles counts the non-empty files, other than *.lock, in the volume's captured subtrees that the seed did not
	// hold. For a pod that started empty, that is every file.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4096
	NewFiles int32 `json:"newFiles,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=35
	// +kubebuilder:validation:Pattern=`^cc-[0-9a-f]{32}$`
	Name string `json:"name,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=71
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	ManifestDigest string `json:"manifestDigest,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4096
	Files int32 `json:"files,omitempty"`
	// +optional
	// +kubebuilder:validation:Minimum=1
	Bytes int64 `json:"bytes,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`
}

// CapturePhase is the outcome of a capture request. Done: the agent stored the tree, or checked a seeded pod's
// volume against its seed. Refused: the request or the volume broke a capture rule. Failed: an error on the node.
// +kubebuilder:validation:Enum=Done;Refused;Failed
type CapturePhase string

const (
	CaptureDone    CapturePhase = "Done"
	CaptureRefused CapturePhase = "Refused"
	CaptureFailed  CapturePhase = "Failed"
)

// NodeIO is read throughput the agent measured, in bytes per second: the disk once per store disk, the mirror once
// after each agent start.
type NodeIO struct {
	// +optional
	DiskReadBps int64 `json:"diskReadBps,omitempty"`
	// +optional
	MirrorReadBps int64 `json:"mirrorReadBps,omitempty"`
	// +optional
	MeasuredAt *metav1.Time `json:"measuredAt,omitempty"`
}

type NodeRevisionStatus struct {
	// +required
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Name string `json:"name"`
	// +required
	Phase RevisionPhase `json:"phase"`
	// Bytes is how much of the revision is on disk.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`
	// ResidentBytes is how much of the revision is in the page cache.
	// +optional
	ResidentBytes int64 `json:"residentBytes,omitempty"`
	// +optional
	VerifiedAt *metav1.Time `json:"verifiedAt,omitempty"`
	// +optional
	FetchSeconds int32 `json:"fetchSeconds,omitempty"`
	// InUse counts the pods that have the revision mounted.
	// +optional
	InUse int32 `json:"inUse,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:validation:Enum=Pending;Fetching;Ready;Failed
type RevisionPhase string

const (
	PhasePending  RevisionPhase = "Pending"
	PhaseFetching RevisionPhase = "Fetching"
	PhaseReady    RevisionPhase = "Ready"
	PhaseFailed   RevisionPhase = "Failed"
)

// +kubebuilder:object:root=true
type NodeCacheList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodeCache `json:"items"`
}
