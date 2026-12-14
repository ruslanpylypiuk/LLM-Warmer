// Package v1alpha1 holds the modelwarm.io/v1alpha1 API: ModelCache, ModelRevision, and NodeCache.
// +kubebuilder:object:generate=true
// +groupName=modelwarm.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var GroupVersion = schema.GroupVersion{Group: "modelwarm.io", Version: "v1alpha1"}

var (
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme   = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&ModelCache{}, &ModelCacheList{},
		&ModelRevision{}, &ModelRevisionList{},
		&NodeCache{}, &NodeCacheList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
