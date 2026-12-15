package v1alpha1

// What a pod says to use a model, and what the webhook writes on it.
const (
	// CacheAnnotation names a ModelCache in the pod's namespace.
	CacheAnnotation = "modelwarm.io/cache"
	// MountPathAnnotation overrides where the model is mounted, /models/<cache> by default.
	MountPathAnnotation = "modelwarm.io/mount-path"
	// RevisionLabel is set to the ModelRevision the pod was given. It is a label so that a watch can select these pods.
	RevisionLabel = "modelwarm.io/revision"

	// CSIDriver is the driver of a model volume, and CSIRevisionAttribute the volume attribute that names its ModelRevision.
	CSIDriver            = "modelwarm.io"
	CSIRevisionAttribute = "revision"
)
