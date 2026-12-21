package compile

import (
	"context"
	"os"
	"sync"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// nodeCacheRules are the CEL rules of the NodeCache CRD, which the API server runs on every write.
var nodeCacheRules = sync.OnceValues(func() (*cel.Validator, error) {
	b, err := os.ReadFile("../../../charts/modelwarm/crds/modelwarm.io_nodecaches.yaml")
	if err != nil {
		return nil, err
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(b, &crd); err != nil {
		return nil, err
	}
	var props apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &props, nil); err != nil {
		return nil, err
	}
	s, err := schema.NewStructural(&props)
	if err != nil {
		return nil, err
	}
	return cel.NewValidator(s, true, celconfig.PerCallLimit), nil
})

// refusal returns what the API server's CEL rules refuse when nc's spec becomes the lists p plans, or nil.
func refusal(nc *v1alpha1.NodeCache, p plan) error {
	rules, err := nodeCacheRules()
	if err != nil {
		return err
	}
	next := nc.DeepCopy()
	next.Spec.Captures, next.Spec.CompileCaches = p.captures, p.entries
	oldObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(nc)
	if err != nil {
		return err
	}
	newObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(next)
	if err != nil {
		return err
	}
	errs, _ := rules.Validate(context.Background(), field.NewPath(""), nil, newObj, oldObj, celconfig.RuntimeCELCostBudget)
	return errs.ToAggregate()
}

func TestRefusalCatchesAChangedEntry(t *testing.T) {
	n := nc(listed(entry(tree, "team-a", "q", t0)))
	if err := refusal(n, plan{entries: []v1alpha1.NodeCompileCache{entry(tree, "team-a", "p", t0)}}); err == nil {
		t.Error("a changed entry passed the CRD's rules")
	}
}
