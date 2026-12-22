package v1alpha1

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
	"sigs.k8s.io/structured-merge-diff/v6/value"
)

const (
	// nodeStatusRoom is left for the status the agent writes besides its compile cache fields: one entry per revision,
	// each with a message of up to a kilobyte, and their managedFields.
	nodeStatusRoom = 128 << 10
	// The longest node name, a DNS-1123 subdomain, and the longest credentialsSecret its pattern admits.
	nodeName   = 253
	secretName = 253

	dnsSubdomain = `^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`
	imageRule    = `self.matches('^[a-zA-Z0-9][a-zA-Z0-9_./:-]*@sha256:[0-9a-f]{64}$')`
)

// The largest NodeCache the CRD admits, stored with the managedFields its three writers' requests record, fits in etcd
// with room left for the rest of the agent's status.
func TestLargestNodeCacheFitsInEtcd(t *testing.T) {
	schema := schemaOf(t, "modelwarm.io_nodecaches.yaml")
	spec, status := schema.Properties["spec"], schema.Properties["status"]
	revisions := spec.Properties["revisions"]
	if revisions.MaxItems == 0 {
		t.Fatal("the CRD does not bound spec.revisions")
	}
	compileNamespaces := listBound(t, "spec.revisions[].compileNamespaces", revisions.Items.Properties["compileNamespaces"], MaxCompileNamespaces)
	if items := revisions.Items.Properties["compileNamespaces"].Items; items.MaxLength != namespaceName || items.Pattern != dnsLabel {
		t.Fatalf("compileNamespaces items are not DNS-1123 labels of at most %d characters", namespaceName)
	}
	captures := listBound(t, "spec.captures", spec.Properties["captures"], MaxCaptures)
	listBound(t, "status.captures", status.Properties["captures"], MaxCaptures)
	trees := listBound(t, "spec.compileCaches", spec.Properties["compileCaches"], MaxCompileCaches)
	listBound(t, "status.compileCaches", status.Properties["compileCaches"], MaxCompileCaches)
	if got := spec.Properties["compileCaches"].Items.Properties["files"].Maximum; got != MaxCompileCacheFiles {
		t.Errorf("the CRD bounds spec.compileCaches[].files at %d, MaxCompileCacheFiles at %d", got, MaxCompileCacheFiles)
	}
	perNamespace := fmt.Sprintf("<= %d)", MaxCompileCachesPerNamespace)
	if !strings.Contains(fmt.Sprint(spec.Properties["compileCaches"].XValidations), perNamespace) {
		t.Errorf("no rule on spec.compileCaches holds %q, MaxCompileCachesPerNamespace", perNamespace)
	}

	entry := spec.Properties["compileCaches"].Items.Properties
	serviceAccount := textBound(t, "spec.compileCaches[].serviceAccount", entry["serviceAccount"], dnsSubdomain)
	pod := textBound(t, "spec.compileCaches[].capturedFrom.pod", entry["capturedFrom"].Properties["pod"], dnsSubdomain)
	message := textBound(t, "status.captures[].message", status.Properties["captures"].Items.Properties["message"], "")
	gpu := status.Properties["gpu"].Properties["models"]
	listBound(t, "status.gpu.models", gpu, MaxGPUModels)
	model := textBound(t, "status.gpu.models[]", *gpu.Items, GPUModelPattern)
	if model != MaxGPUModelLength {
		t.Fatalf("the CRD bounds status.gpu.models[] at %d characters, MaxGPUModelLength at %d", model, MaxGPUModelLength)
	}
	if got := status.Properties["gpu"].Properties["driverMajor"].Pattern; got != DriverMajorPattern {
		t.Fatalf("status.gpu.driverMajor has pattern %q, DriverMajorPattern is %q", got, DriverMajorPattern)
	}
	images := listBound(t, "spec.images", spec.Properties["images"], MaxNodeImages)
	listBound(t, "status.images", status.Properties["images"], MaxNodeImages)
	ref := refBound(t, "spec.images[].ref", spec.Properties["images"].Items.Properties["ref"])
	refBound(t, "status.images[].ref", status.Properties["images"].Items.Properties["ref"])
	imageMessage := textBound(t, "status.images[].message", status.Properties["images"].Items.Properties["message"], "")

	node := strings.Repeat("n", nodeName)
	nodeUID := types.UID("8e0a3b4c-5d6e-4f70-8192-a3b4c5d6e7f8")
	nc := NodeCache{
		TypeMeta: metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "NodeCache"},
		ObjectMeta: metav1.ObjectMeta{
			Name: node, UID: nodeUID, ResourceVersion: "18446744073709551615", Generation: math.MaxInt64, CreationTimestamp: metav1.Now(),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: node, UID: nodeUID}},
		},
	}

	// The compile reconciler applies spec.captures and spec.compileCaches as modelwarm-compile.
	compile := fieldpath.NewSet()
	treeNamespaces := namespaces(trees / MaxCompileCachesPerNamespace)
	for i := range captures {
		c := NodeCapture{PodUID: podUID(i), CompileKey: largestKey(treeNamespaces[0], serviceAccount, i)}
		nc.Spec.Captures = append(nc.Spec.Captures, c)
		addObject(t, compile, fieldpath.MakePathOrDie("spec", "captures", fieldpath.KeyByFields("podUID", string(c.PodUID))), c)
	}
	for i := range trees {
		c := NodeCompileCache{
			Name: treeName(i), CompileKey: largestKey(treeNamespaces[i%len(treeNamespaces)], serviceAccount, i),
			ManifestDigest: digest(i), Files: MaxCompileCacheFiles, Bytes: math.MaxInt64,
			CapturedFrom: CaptureOrigin{Pod: strings.Repeat("p", pod), At: metav1.Now()},
		}
		nc.Spec.CompileCaches = append(nc.Spec.CompileCaches, c)
		addObject(t, compile, fieldpath.MakePathOrDie("spec", "compileCaches", fieldpath.KeyByFields("name", c.Name)), c)
	}
	compileEntry := managedEntry(t, compile, "")
	compileEntry.Manager, compileEntry.Operation = "modelwarm-compile", metav1.ManagedFieldsOperationApply

	// The agent's status update. A Refused answer with a seed is the largest the CRD admits.
	agent := fieldpath.NewSet()
	nc.Status.GPU = &NodeGPU{DriverMajor: "9999"}
	for i := range gpu.MaxItems {
		nc.Status.GPU.Models = append(nc.Status.GPU.Models, gpuName(i, model))
	}
	addObject(t, agent, fieldpath.MakePathOrDie("status", "gpu"), nc.Status.GPU)
	for _, c := range nc.Spec.CompileCaches {
		s := NodeCompileCacheStatus{Name: c.Name, Phase: TreeReady, Bytes: math.MaxInt64}
		nc.Status.CompileCaches = append(nc.Status.CompileCaches, s)
		addObject(t, agent, fieldpath.MakePathOrDie("status", "compileCaches", fieldpath.KeyByFields("name", s.Name)), s)
	}
	for i, c := range nc.Spec.Captures {
		s := NodeCaptureStatus{PodUID: c.PodUID, Phase: CaptureRefused, Seed: treeName(i), Message: expandingText(message)}
		nc.Status.Captures = append(nc.Status.Captures, s)
		addObject(t, agent, fieldpath.MakePathOrDie("status", "captures", fieldpath.KeyByFields("podUID", string(s.PodUID))), s)
	}
	// A Present image with a message is the largest pull state the CRD admits.
	for i := range images {
		r := ImageRef(fmt.Sprintf("%s@sha256:%064x", strings.Repeat("r", ref-len("@sha256:")-64), i))
		nc.Spec.Images = append(nc.Spec.Images, NodeImage{Ref: r, PlacedAt: metav1.Now()})
		s := NodeImageStatus{Ref: r, Phase: ImagePresent, PullSeconds: math.MaxInt32, Message: expandingText(imageMessage)}
		nc.Status.Images = append(nc.Status.Images, s)
		addObject(t, agent, fieldpath.MakePathOrDie("status", "images", fieldpath.KeyByFields("ref", string(s.Ref))), s)
	}
	agentEntry := managedEntry(t, agent, "status")
	agentEntry.Manager = "modelwarm-agent"

	size := func(n int) int {
		managed := fieldpath.NewSet(fieldpath.MakePathOrDie("metadata", "ownerReferences", fieldpath.KeyByFields("uid", string(nodeUID))))
		nc.Spec.Revisions, nc.Annotations = nil, map[string]string{}
		for i := range revisions.MaxItems {
			authorized := namespaces(n)
			rev := NodeRevision{
				Name: fmt.Sprintf("hf-%060d", i), AuthorizedNamespaces: authorized, CompileNamespaces: authorized[:min(n, compileNamespaces)],
				Warm: WarmOnMount, Source: SourceOrigin, CredentialsSecret: strings.Repeat("s", secretName),
			}
			nc.Spec.Revisions = append(nc.Spec.Revisions, rev)
			addObject(t, managed, fieldpath.MakePathOrDie("spec", "revisions", fieldpath.KeyByFields("name", rev.Name)), rev)
			placed := PlacedAnnotationPrefix + rev.Name
			nc.Annotations[placed] = "2026-12-21T12:00:00Z"
			managed.Insert(fieldpath.MakePathOrDie("metadata", "annotations", placed))
		}
		// Placement applies spec.images with spec.revisions.
		for _, im := range nc.Spec.Images {
			addObject(t, managed, fieldpath.MakePathOrDie("spec", "images", fieldpath.KeyByFields("ref", string(im.Ref))), im)
		}
		placement := managedEntry(t, managed, "")
		placement.Manager, placement.Operation = "modelwarm-placement", metav1.ManagedFieldsOperationApply
		nc.ManagedFields = []metav1.ManagedFieldsEntry{placement, compileEntry, agentEntry}
		return stored(t, nc)
	}
	list := revisions.Items.Properties["authorizedNamespaces"]
	n := namespaceBound(t, list, nodeStatusRoom, size)
	got := size(n)
	t.Logf("%d revisions with %d authorized and %d compile namespaces each, %d capture requests and answers, %d compile caches and %d images take %d bytes, leaving %d",
		revisions.MaxItems, n, compileNamespaces, captures, trees, images, got, etcdLimit-nodeStatusRoom-got)
	fitsInEtcd(t, got, nodeStatusRoom)
}

// listBound fails unless the CRD bounds list at want, the constant the controller keeps to, and returns the bound.
func listBound(t *testing.T, path string, list bounds, want int) int {
	t.Helper()
	if list.MaxItems != want {
		t.Fatalf("the CRD bounds %s at %d items, the Go constant at %d", path, list.MaxItems, want)
	}
	return list.MaxItems
}

// textBound returns a string field's maxLength, after checking that its pattern is the one this test builds the
// field's worst case for.
func textBound(t *testing.T, path string, s bounds, pattern string) int {
	t.Helper()
	if s.MaxLength == 0 {
		t.Fatalf("the CRD does not bound %s", path)
	}
	if s.Pattern != pattern {
		t.Fatalf("%s has pattern %q, and this test builds its longest value for %q", path, s.Pattern, pattern)
	}
	return s.MaxLength
}

// refBound returns an image reference's maxLength, after checking that its rule is the one whose characters JSON
// writes as one byte each.
func refBound(t *testing.T, path string, s bounds) int {
	t.Helper()
	if s.MaxLength == 0 {
		t.Fatalf("the CRD does not bound %s", path)
	}
	if len(s.XValidations) != 1 || s.XValidations[0].Rule != imageRule {
		t.Fatalf("%s has rules %v, and this test builds its longest value for %q", path, s.XValidations, imageRule)
	}
	return s.MaxLength
}

func largestKey(namespace string, serviceAccount, i int) CompileKey {
	return CompileKey{Namespace: namespace, ServiceAccount: strings.Repeat("s", serviceAccount), Revision: fmt.Sprintf("hf-%060d", i), PodKey: digest(i)}
}

func podUID(i int) types.UID { return types.UID(fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i)) }
func treeName(i int) string  { return fmt.Sprintf("cc-%032x", i) }
func digest(i int) string    { return fmt.Sprintf("sha256:%064x", i) }

// expandingText is n characters that JSON writes as 6 bytes each.
func expandingText(n int) string {
	out := make([]rune, n)
	for i := range out {
		out[i] = expanding[i%len(expanding)]
	}
	return string(out)
}

// gpuName is the i-th of a sorted set of n-character GPU model names, of the printable characters that JSON writes
// longest: '&', '<' and '>', each 6 bytes, and in a managedFields key 7.
func gpuName(i, n int) string {
	const digits = "&<>"
	out := []byte(strings.Repeat(digits[:1], n))
	for j := n - 1; i > 0; j, i = j-1, i/len(digits) {
		out[j] = digits[i%len(digits)]
	}
	return string(out)
}

// addObject adds to fields the path of obj at at, and of each of its members in turn, as the API server records the
// fields of a request that sets obj there.
func addObject(t *testing.T, fields *fieldpath.Set, at fieldpath.Path, obj any) {
	t.Helper()
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	addValue(fields, at, v)
}

func addValue(fields *fieldpath.Set, at fieldpath.Path, v any) {
	fields.Insert(at)
	switch v := v.(type) {
	case map[string]any:
		for k, m := range v {
			addValue(fields, append(at.Copy(), fieldpath.PathElement{FieldName: &k}), m)
		}
	case []any:
		for _, s := range v {
			fields.Insert(append(at.Copy(), fieldpath.PathElement{Value: ptr(value.NewValueInterface(s))}))
		}
	}
}

func ptr[T any](v T) *T { return &v }
