package v1alpha1

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// ModelRevision is one immutable model artifact: a source commit and its file manifest.
// The controller writes spec once and owns status. Its name is a DNS label so it can name a directory in a node store.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=mrev
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$')",message="name must be a DNS-1123 label"
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.source.huggingFace.repo`
// +kubebuilder:printcolumn:name="Commit",type=string,JSONPath=`.spec.source.huggingFace.commit`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ModelRevision struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   ModelRevisionSpec   `json:"spec"`
	Status ModelRevisionStatus `json:"status,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type ModelRevisionSpec struct {
	// +required
	Source RevisionSource `json:"source"`

	// Files is the manifest, one entry per file, keyed by path. With path, its bound keeps the largest revision within
	// etcd's 1.5 MiB limit on an object.
	// +required
	// +listType=map
	// +listMapKey=path
	// +kubebuilder:validation:MaxItems=400
	Files []RevisionFile `json:"files"`

	// ManifestDigest is the sha256 of the canonical file list, as internal/manifest computes it.
	// +required
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	ManifestDigest string `json:"manifestDigest"`
}

// RevisionSource pins a source to one commit. Exactly one member is set.
// +kubebuilder:validation:XValidation:rule="[has(self.huggingFace)].filter(x, x).size() == 1",message="exactly one source must be set"
type RevisionSource struct {
	// +optional
	HuggingFace *HuggingFaceCommit `json:"huggingFace,omitempty"`
}

type HuggingFaceCommit struct {
	// +required
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`
	Repo string `json:"repo"`
	// +required
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{40}$`
	Commit string `json:"commit"`
}

type RevisionFile struct {
	// Path is slash-separated and relative to the revision root.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Path string `json:"path"`
	// +required
	// +kubebuilder:validation:Minimum=0
	Size int64 `json:"size"`
	// Digest is sha256 for LFS files and the git blob sha1 for the rest.
	// +required
	// +kubebuilder:validation:Pattern=`^(sha256:[0-9a-f]{64}|gitsha1:[0-9a-f]{40})$`
	Digest string `json:"digest"`
}

// MaxAuthorizedNamespaces is the most namespaces one revision may be authorized for. The CRDs bound both
// ModelRevision.status.authorizedNamespaces and NodeCache.spec.revisions[].authorizedNamespaces at it, so that the
// largest NodeCache, 64 revisions each authorized for this many namespaces, fits in etcd's 1.5 MiB limit on an object.
const MaxAuthorizedNamespaces = 128

type ModelRevisionStatus struct {
	// AuthorizedNamespaces lists the namespaces that proved origin access with their own token, at most 128
	// (MaxAuthorizedNamespaces).
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	AuthorizedNamespaces []string `json:"authorizedNamespaces,omitempty"`
	// +optional
	Mirror *Mirror `json:"mirror,omitempty"`
	// Origin is set, when the controller does not mirror, once nodes may fetch the revision from its origin.
	// +optional
	Origin *Origin `json:"origin,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Mirror is the verified in-region copy that agents fetch from.
type Mirror struct {
	// +required
	URI string `json:"uri"`
	// +optional
	VerifiedAt *metav1.Time `json:"verifiedAt,omitempty"`
}

// Origin is what nodes need to fetch a revision from its origin.
type Origin struct {
	// CredentialsSecret is the Secret, in the controller's namespace, that holds a copy of an authorized namespace's
	// token. Empty when no authorized namespace names a token, as for a public repo.
	// +optional
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
}

// Manifest parses Files into a manifest.Manifest and checks that it hashes to ManifestDigest.
func (s ModelRevisionSpec) Manifest() (manifest.Manifest, error) {
	want, err := manifest.ParseDigest(s.ManifestDigest)
	if err != nil {
		return manifest.Manifest{}, err
	}
	files := make([]manifest.File, len(s.Files))
	for i, f := range s.Files {
		d, err := manifest.ParseDigest(f.Digest)
		if err != nil {
			return manifest.Manifest{}, fmt.Errorf("file %q: %w", f.Path, err)
		}
		files[i] = manifest.File{Path: f.Path, Size: f.Size, Digest: d}
	}
	m, err := manifest.New(files)
	if err != nil {
		return manifest.Manifest{}, err
	}
	if got := m.Digest(); got != want {
		return manifest.Manifest{}, fmt.Errorf("manifest digest is %v, spec says %v", got, want)
	}
	return m, nil
}

// +kubebuilder:object:root=true
type ModelRevisionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelRevision `json:"items"`
}
