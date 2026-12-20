package v1alpha1

import (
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
	// nodeStatusRoom is left for the status the agent writes: one entry per revision, each with a message of up to a
	// kilobyte, and their managedFields.
	nodeStatusRoom = 128 << 10
	// The longest node name, a DNS-1123 subdomain, and the longest credentialsSecret its pattern admits.
	nodeName   = 253
	secretName = 253
)

// The largest NodeCache the CRD admits, stored with the managedFields placement's apply records, fits in etcd with room
// left for the agent's status.
func TestLargestNodeCacheFitsInEtcd(t *testing.T) {
	revisions := schemaOf(t, "modelwarm.io_nodecaches.yaml").Properties["spec"].Properties["revisions"]
	if revisions.MaxItems == 0 {
		t.Fatal("the CRD does not bound spec.revisions")
	}
	node := strings.Repeat("n", nodeName)
	nodeUID := types.UID("8e0a3b4c-5d6e-4f70-8192-a3b4c5d6e7f8")
	nc := NodeCache{
		TypeMeta: metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "NodeCache"},
		ObjectMeta: metav1.ObjectMeta{
			Name: node, UID: nodeUID, ResourceVersion: "18446744073709551615", Generation: math.MaxInt64, CreationTimestamp: metav1.Now(),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: node, UID: nodeUID}},
		},
	}
	size := func(n int) int {
		managed := fieldpath.NewSet(fieldpath.MakePathOrDie("metadata", "ownerReferences", fieldpath.KeyByFields("uid", string(nodeUID))))
		nc.Spec.Revisions = nil
		for i := range revisions.MaxItems {
			rev := NodeRevision{
				Name: fmt.Sprintf("hf-%060d", i), AuthorizedNamespaces: namespaces(n),
				Warm: WarmOnMount, Source: SourceOrigin, CredentialsSecret: strings.Repeat("s", secretName),
			}
			nc.Spec.Revisions = append(nc.Spec.Revisions, rev)
			key := fieldpath.KeyByFields("name", rev.Name)
			managed.Insert(fieldpath.MakePathOrDie("spec", "revisions", key))
			for _, f := range []string{"name", "warm", "source", "credentialsSecret", "authorizedNamespaces"} {
				managed.Insert(fieldpath.MakePathOrDie("spec", "revisions", key, f))
			}
			for _, ns := range rev.AuthorizedNamespaces {
				managed.Insert(fieldpath.MakePathOrDie("spec", "revisions", key, "authorizedNamespaces", value.NewValueInterface(ns)))
			}
		}
		placement := managedEntry(t, managed, "")
		placement.Manager, placement.Operation = "modelwarm-placement", metav1.ManagedFieldsOperationApply
		nc.ManagedFields = []metav1.ManagedFieldsEntry{placement}
		return stored(t, nc)
	}
	list := revisions.Items.Properties["authorizedNamespaces"]
	n := namespaceBound(t, list, nodeStatusRoom, size)
	got := size(n)
	t.Logf("%d revisions with %d authorized namespaces each take %d bytes", revisions.MaxItems, n, got)
	fitsInEtcd(t, got, nodeStatusRoom)
}
