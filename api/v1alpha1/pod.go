package v1alpha1

// What a pod says to use a model, and what the webhook and the controller write on it.
const (
	// CacheAnnotation names a ModelCache in the pod's namespace.
	CacheAnnotation = "modelwarm.io/cache"
	// MountPathAnnotation overrides where the model is mounted, /models/<cache> by default.
	MountPathAnnotation = "modelwarm.io/mount-path"
	// RevisionLabel is set to the ModelRevision the pod was given. It is a label so that a watch can select these pods.
	RevisionLabel = "modelwarm.io/revision"
	// ColdstartAnnotation is the JSON breakdown of the pod's cold start, or why there is none. The controller writes it
	// once, when the pod is first Ready.
	ColdstartAnnotation = "modelwarm.io/coldstart"
	// CompileCacheGate is the readiness gate the webhook adds to a pod whose compile cache volume can be captured, and
	// the type of the pod condition the controller sets True once it has the pod's compile cache result, with the
	// result as the reason. A pod with the volume and no gate gets the condition too, with the result Skipped.
	CompileCacheGate = "modelwarm.io/compile-cache"

	// CSIDriver is the driver of a model volume, and CSIRevisionAttribute the volume attribute that names its ModelRevision.
	CSIDriver            = "modelwarm.io"
	CSIRevisionAttribute = "revision"
)
