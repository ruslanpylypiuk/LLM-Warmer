package v1alpha1

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/value"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const (
	weightsDigest = "sha256:5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03"
	configDigest  = "gitsha1:ce013625030ba8dba906f756967f9e9ca394464a"
)

// specWithDigest returns a spec whose files are listed out of path order and whose manifestDigest is computed independently
// from the same entries, so Manifest must sort before hashing to agree with it.
func specWithDigest(t *testing.T) ModelRevisionSpec {
	t.Helper()
	files := []RevisionFile{
		{Path: "model.safetensors", Size: 6, Digest: weightsDigest},
		{Path: "config.json", Size: 6, Digest: configDigest},
	}
	var mfs []manifest.File
	for _, f := range files {
		d, err := manifest.ParseDigest(f.Digest)
		if err != nil {
			t.Fatal(err)
		}
		mfs = append(mfs, manifest.File{Path: f.Path, Size: f.Size, Digest: d})
	}
	m, err := manifest.New(mfs)
	if err != nil {
		t.Fatal(err)
	}
	return ModelRevisionSpec{
		Source:         RevisionSource{HuggingFace: &HuggingFaceCommit{Repo: "Qwen/Qwen2.5-0.5B", Commit: strings.Repeat("a", 40)}},
		Files:          files,
		ManifestDigest: m.Digest().String(),
	}
}

func TestManifestParsesMatchingSpec(t *testing.T) {
	spec := specWithDigest(t)
	m, err := spec.Manifest()
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if m.Digest().String() != spec.ManifestDigest {
		t.Errorf("digest = %v, want %v", m.Digest(), spec.ManifestDigest)
	}
	if m.Len() != 2 || m.Size() != 12 {
		t.Errorf("got %d files of %d bytes, want 2 files of 12 bytes", m.Len(), m.Size())
	}
	if first := m.Files()[0].Path; first != "config.json" {
		t.Errorf("first file = %q, want config.json (path order)", first)
	}
}

func TestManifestRejects(t *testing.T) {
	for name, mutate := range map[string]func(*ModelRevisionSpec){
		"digest mismatch":          func(s *ModelRevisionSpec) { s.Files[0].Size++ },
		"wrong manifestDigest":     func(s *ModelRevisionSpec) { s.ManifestDigest = weightsDigest },
		"bad manifestDigest":       func(s *ModelRevisionSpec) { s.ManifestDigest = "sha256:xyz" },
		"bad file digest":          func(s *ModelRevisionSpec) { s.Files[1].Digest = "md5:abc" },
		"path escapes revision":    func(s *ModelRevisionSpec) { s.Files[0].Path = "../model.safetensors" },
		"duplicate path":           func(s *ModelRevisionSpec) { s.Files[1].Path = s.Files[0].Path },
		"reserved completion name": func(s *ModelRevisionSpec) { s.Files[0].Path = manifest.ReservedPrefix },
	} {
		t.Run(name, func(t *testing.T) {
			spec := specWithDigest(t)
			mutate(&spec)
			if _, err := spec.Manifest(); err == nil {
				t.Fatal("Manifest succeeded, want error")
			}
		})
	}
}

const (
	// etcdLimit is the largest request etcd takes by default (--max-request-bytes), so the largest object it stores.
	etcdLimit = 1536 << 10
	// statusRoom is left for what the controller adds to a revision besides its authorized namespaces: the Mirrored
	// condition, the mirror's URI, the origin's Secret, and the annotation GC sets.
	statusRoom = 64 << 10
	// namespaceName is the longest namespace name, a DNS-1123 label.
	namespaceName = 63
	dnsLabel      = `^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
)

// expanding are characters that JSON writes as a 6-byte escape, \u00XX, and a managedFields key, which escapes that
// escape, as 7 bytes. No other character takes more.
var expanding = []rune("\x01\x02\x03\x04\x05\x06\x07\x0b\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f")

// bounds is the part of a CRD's OpenAPI schema that bounds an object's size.
type bounds struct {
	MaxItems     int               `json:"maxItems"`
	MaxLength    int               `json:"maxLength"`
	Maximum      int               `json:"maximum"`
	Pattern      string            `json:"pattern"`
	Items        *bounds           `json:"items"`
	Properties   map[string]bounds `json:"properties"`
	XValidations []struct {
		Rule string `json:"rule"`
	} `json:"x-kubernetes-validations"`
}

// schemaOf reads the bounds of the generated CRD in file.
func schemaOf(t *testing.T, file string) bounds {
	t.Helper()
	b, err := os.ReadFile("../../charts/modelwarm/crds/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema bounds `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &crd); err != nil {
		t.Fatal(err)
	}
	return crd.Spec.Versions[0].Schema.OpenAPIV3Schema
}

// namespaces returns n distinct namespace names of the longest length.
func namespaces(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%0*d", namespaceName, i)
	}
	return out
}

// namespaceBound checks the CRD's bounds on an authorizedNamespaces list and returns its maxItems, which must be
// MaxAuthorizedNamespaces, where the controller stops adding namespaces. Without one, it fails with how few namespaces
// already make size, the stored object's bytes with n namespaces in each such list, go past etcd's limit with room left.
func namespaceBound(t *testing.T, list bounds, room int, size func(n int) int) int {
	t.Helper()
	if list.MaxItems == 0 {
		n := 1
		for size(n)+room <= etcdLimit {
			n *= 2
		}
		t.Fatalf("the CRD does not bound authorizedNamespaces, and %d namespaces already make %d bytes with %d left for the rest, over etcd's %d",
			n, size(n), room, etcdLimit)
	}
	if list.MaxItems != MaxAuthorizedNamespaces {
		t.Errorf("the CRD bounds authorizedNamespaces at %d, the controller at MaxAuthorizedNamespaces, %d", list.MaxItems, MaxAuthorizedNamespaces)
	}
	if list.Items == nil || list.Items.MaxLength != namespaceName || list.Items.Pattern != dnsLabel {
		t.Fatalf("authorizedNamespaces items are not DNS-1123 labels of at most %d characters, so one could take 6 bytes a character", namespaceName)
	}
	return list.MaxItems
}

// fitsInEtcd fails unless an object stored as size bytes leaves room in etcd.
func fitsInEtcd(t *testing.T, size, room int) {
	t.Helper()
	if n := size + room; n > etcdLimit {
		t.Errorf("with %d bytes left for the rest that makes %d, over etcd's %d", room, n, etcdLimit)
	}
}

// The largest ModelRevision the CRD admits, stored with the managedFields the API server records when the controller
// creates it and authorizes namespaces on it, fits in etcd with room left for the rest of its status.
func TestLargestRevisionFitsInEtcd(t *testing.T) {
	schema := schemaOf(t, "modelwarm.io_modelrevisions.yaml")
	spec := schema.Properties["spec"]
	files := spec.Properties["files"]
	maxPath, maxRepo := files.Items.Properties["path"].MaxLength, spec.Properties["source"].Properties["huggingFace"].Properties["repo"].MaxLength
	if files.MaxItems == 0 || maxPath == 0 || maxRepo == 0 {
		t.Fatalf("the CRD does not bound spec.files (maxItems %d), their path (maxLength %d), or the repo (maxLength %d)", files.MaxItems, maxPath, maxRepo)
	}

	rev := ModelRevision{
		TypeMeta: metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "ModelRevision"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "hf-" + strings.Repeat("f", 60), UID: "8e0a3b4c-5d6e-4f70-8192-a3b4c5d6e7f8",
			ResourceVersion: "18446744073709551615", Generation: math.MaxInt64, CreationTimestamp: metav1.Now(),
		},
		Spec: ModelRevisionSpec{
			Source:         RevisionSource{HuggingFace: &HuggingFaceCommit{Repo: strings.Repeat("a", maxRepo), Commit: strings.Repeat("0", 40)}},
			ManifestDigest: weightsDigest,
		},
	}
	managed := fieldpath.NewSet(
		fieldpath.MakePathOrDie("spec", "source", "huggingFace", "repo"),
		fieldpath.MakePathOrDie("spec", "source", "huggingFace", "commit"),
		fieldpath.MakePathOrDie("spec", "manifestDigest"),
	)
	for i := range files.MaxItems {
		path := make([]rune, maxPath)
		for j, n := 0, i; j < maxPath; j, n = j+1, n/len(expanding) {
			path[j] = expanding[n%len(expanding)]
		}
		rev.Spec.Files = append(rev.Spec.Files, RevisionFile{Path: string(path), Size: math.MaxInt64, Digest: weightsDigest})
		key := fieldpath.KeyByFields("path", string(path))
		managed.Insert(fieldpath.MakePathOrDie("spec", "files", key))
		for _, f := range []string{"digest", "path", "size"} {
			managed.Insert(fieldpath.MakePathOrDie("spec", "files", key, f))
		}
	}
	specFields := managedEntry(t, managed, "")
	size := func(n int) int {
		rev.Status.AuthorizedNamespaces = namespaces(n)
		authorized := fieldpath.NewSet(fieldpath.MakePathOrDie("status", "authorizedNamespaces"))
		for _, ns := range rev.Status.AuthorizedNamespaces {
			authorized.Insert(fieldpath.MakePathOrDie("status", "authorizedNamespaces", value.NewValueInterface(ns)))
		}
		rev.ManagedFields = []metav1.ManagedFieldsEntry{specFields, managedEntry(t, authorized, "status")}
		return stored(t, rev)
	}
	n := namespaceBound(t, schema.Properties["status"].Properties["authorizedNamespaces"], statusRoom, size)
	got := size(n)
	t.Logf("%d files with %d-character paths and %d authorized namespaces take %d bytes", files.MaxItems, maxPath, n, got)
	fitsInEtcd(t, got, statusRoom)
}

// managedEntry is the managedFields entry the API server records for the controller's update of fields, through
// subresource when it is not empty.
func managedEntry(t *testing.T, fields *fieldpath.Set, subresource string) metav1.ManagedFieldsEntry {
	t.Helper()
	b, err := fields.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	return metav1.ManagedFieldsEntry{
		Manager: "modelwarm-controller", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: GroupVersion.String(),
		Time: &now, FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(string(b)), Subresource: subresource,
	}
}

func stored(t *testing.T, obj any) int {
	t.Helper()
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}
