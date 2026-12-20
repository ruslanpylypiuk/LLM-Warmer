package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

type NodeCacheSpec struct {
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Revisions []NodeRevision `json:"revisions,omitempty"`
}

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
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NodeIO is read throughput the agent measured, in bytes per second: the disk once per store disk, the mirror once
// after each agent start.
type NodeIO struct {
	DiskReadBps   int64 `json:"diskReadBps"`
	MirrorReadBps int64 `json:"mirrorReadBps"`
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
