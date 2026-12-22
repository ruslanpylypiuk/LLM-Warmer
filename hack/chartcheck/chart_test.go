// Package chartcheck renders charts/modelwarm with helm and checks what the rendered objects allow. It needs helm on
// the PATH, as make check has, and skips without it.
package chartcheck

import (
	"bytes"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const (
	release  = "modelwarm-system"
	nodeNs   = "modelwarm-system-node"
	agentSA  = "modelwarm-agent"
	chartDir = "../../charts/modelwarm"
)

type rendered []unstructured.Unstructured

// clusterScoped are the kinds the chart renders that have no namespace. helm installs every other object without one
// into the release namespace.
var clusterScoped = []string{"Namespace", "ClusterRole", "ClusterRoleBinding", "CSIDriver", "CustomResourceDefinition",
	"MutatingWebhookConfiguration", "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}

func helmTemplate(t *testing.T, sets ...string) (rendered, error) {
	t.Helper()
	return helmTemplateOn(t, "", sets...)
}

// helmTemplateOn renders the chart as for a cluster of the given Kubernetes version, or of helm's default when it is
// empty.
func helmTemplateOn(t *testing.T, kube string, sets ...string) (rendered, error) {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not on the PATH")
	}
	args := []string{"template", "modelwarm", chartDir, "--namespace", release}
	if kube != "" {
		args = append(args, "--kube-version", kube)
	}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(helm, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.New(stderr.String())
	}
	var objs rendered
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var m map[string]any
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			return objs, nil
		} else if err != nil {
			t.Fatal(err)
		}
		if m == nil {
			continue
		}
		o := unstructured.Unstructured{Object: m}
		if o.GetNamespace() == "" && !slices.Contains(clusterScoped, o.GetKind()) {
			o.SetNamespace(release)
		}
		objs = append(objs, o)
	}
}

func render(t *testing.T, sets ...string) rendered {
	t.Helper()
	return renderOn(t, "", sets...)
}

func renderOn(t *testing.T, kube string, sets ...string) rendered {
	t.Helper()
	objs, err := helmTemplateOn(t, kube, sets...)
	if err != nil {
		t.Fatalf("helm template %v: %v", sets, err)
	}
	return objs
}

// each decodes every rendered object of kind into a T.
func each[T any](t *testing.T, objs rendered, kind string) []T {
	t.Helper()
	var out []T
	for _, o := range objs {
		if o.GetKind() != kind {
			continue
		}
		var v T
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &v); err != nil {
			t.Fatalf("%s %s: %v", kind, o.GetName(), err)
		}
		out = append(out, v)
	}
	return out
}

// grant is a role bound to the agent: in one namespace, or everywhere when namespace is empty.
type grant struct {
	namespace string
	rules     []rbacv1.PolicyRule
}

func agentGrants(t *testing.T, objs rendered) []grant {
	t.Helper()
	isAgent := func(subjects []rbacv1.Subject) bool {
		return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
			return s.Kind == "ServiceAccount" && s.Name == agentSA && s.Namespace == release
		})
	}
	roles := map[string][]rbacv1.PolicyRule{}
	for _, r := range each[rbacv1.Role](t, objs, "Role") {
		roles["Role/"+r.Namespace+"/"+r.Name] = r.Rules
	}
	for _, r := range each[rbacv1.ClusterRole](t, objs, "ClusterRole") {
		roles["ClusterRole//"+r.Name] = r.Rules
	}
	var out []grant
	for _, b := range each[rbacv1.ClusterRoleBinding](t, objs, "ClusterRoleBinding") {
		if isAgent(b.Subjects) {
			out = append(out, grant{"", roles["ClusterRole//"+b.RoleRef.Name]})
		}
	}
	for _, b := range each[rbacv1.RoleBinding](t, objs, "RoleBinding") {
		if !isAgent(b.Subjects) {
			continue
		}
		key := "Role/" + b.Namespace + "/" + b.RoleRef.Name
		if b.RoleRef.Kind == "ClusterRole" {
			key = "ClusterRole//" + b.RoleRef.Name
		}
		out = append(out, grant{b.Namespace, roles[key]})
	}
	return out
}

// allows reports whether a grant lets the agent do verb on a core resource in namespace. A rule limited to resource
// names counts, since the question is whether the agent can reach the resource at all.
func allows(grants []grant, namespace, resource, verb string) bool {
	return allowsIn(grants, "", namespace, resource, verb)
}

func allowsIn(grants []grant, group, namespace, resource, verb string) bool {
	has := func(list []string, v string) bool { return slices.Contains(list, v) || slices.Contains(list, "*") }
	for _, g := range grants {
		if g.namespace != "" && g.namespace != namespace {
			continue
		}
		for _, r := range g.rules {
			if has(r.APIGroups, group) && has(r.Resources, resource) && has(r.Verbs, verb) {
				return true
			}
		}
	}
	return false
}

// The agent runs on every GPU node, as root, privileged. Whoever is root on one of them holds its token, so the token
// must not reach a namespace where creating a pod or reading a Secret leads to the controller's rights.
func TestAgentRights(t *testing.T) {
	for _, mode := range []struct {
		name    string
		sets    []string
		secrets bool
	}{
		{"direct", nil, true},
		{"mirror", []string{"mirror.bucket=mirror"}, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			g := agentGrants(t, render(t, mode.sets...))
			for _, ns := range []string{release, "team-a"} {
				for _, verb := range []string{"create", "get", "list", "delete"} {
					if allows(g, ns, "pods", verb) {
						t.Errorf("the agent may %s pods in %s", verb, ns)
					}
					if allows(g, ns, "secrets", verb) {
						t.Errorf("the agent may %s secrets in %s", verb, ns)
					}
				}
			}
			for _, verb := range []string{"create", "get", "list", "watch", "delete"} {
				if !allows(g, nodeNs, "pods", verb) {
					t.Errorf("the agent may not %s its reader pods in %s", verb, nodeNs)
				}
			}
			if got := allows(g, nodeNs, "secrets", "get"); got != mode.secrets {
				t.Errorf("the agent may get token copies in %s: %v, want %v", nodeNs, got, mode.secrets)
			}
			for _, verb := range []string{"list", "watch", "create", "update", "delete"} {
				if allows(g, nodeNs, "secrets", verb) {
					t.Errorf("the agent may %s secrets in %s", verb, nodeNs)
				}
			}
		})
	}
}

// The agent's Events are about its NodeCache, which has no namespace, so they land in default. A token that may write
// Events anywhere else could forge them about other tenants' pods.
func TestAgentEvents(t *testing.T) {
	objs := render(t)
	for _, r := range each[rbacv1.ClusterRole](t, objs, "ClusterRole") {
		if r.Name != "modelwarm-agent" {
			continue
		}
		for _, rule := range r.Rules {
			if slices.Contains(rule.Resources, "events") || slices.Contains(rule.Resources, "*") {
				t.Errorf("the agent's ClusterRole grants %+v", rule)
			}
		}
	}
	g := agentGrants(t, objs)
	for _, verb := range []string{"create", "patch"} {
		if !allowsIn(g, "events.k8s.io", "default", "events", verb) {
			t.Errorf("the agent may not %s Events in default", verb)
		}
		for _, ns := range []string{release, nodeNs, "team-a"} {
			if allowsIn(g, "events.k8s.io", ns, "events", verb) || allowsIn(g, "", ns, "events", verb) {
				t.Errorf("the agent may %s Events in %s", verb, ns)
			}
		}
	}
}

// The agent is the node's CSI plugin, so it runs at system-node-critical unless the value names another class or none.
func TestAgentPriorityClass(t *testing.T) {
	for _, tc := range []struct {
		sets []string
		want string
	}{
		{nil, "system-node-critical"},
		{[]string{"agent.priorityClassName=gpu-system"}, "gpu-system"},
		{[]string{"agent.priorityClassName="}, ""},
	} {
		ds := each[appsv1.DaemonSet](t, render(t, tc.sets...), "DaemonSet")
		if len(ds) != 1 {
			t.Fatalf("%d DaemonSets, want the agent's", len(ds))
		}
		if got := ds[0].Spec.Template.Spec.PriorityClassName; got != tc.want {
			t.Errorf("%v: priorityClassName %q, want %q", tc.sets, got, tc.want)
		}
	}
}

// Each agent reads by name only the ModelRevisions its NodeCache names. A right to list or watch them would let every
// node cache every ModelRevision in the cluster.
func TestAgentReadsModelRevisionsByName(t *testing.T) {
	g := agentGrants(t, render(t))
	if !allowsIn(g, "modelwarm.io", "", "modelrevisions", "get") {
		t.Error("the agent may not get ModelRevisions")
	}
	for _, verb := range []string{"list", "watch"} {
		if allowsIn(g, "modelwarm.io", "", "modelrevisions", verb) {
			t.Errorf("the agent may %s ModelRevisions", verb)
		}
	}
}

// The node namespace holds the readers and the token copies nodes read, both made at run time. The chart puts in it
// nothing but the namespace's RBAC, and Pod Security there must admit a reader's read-only hostPath.
func TestNodeNamespace(t *testing.T) {
	for _, tc := range []struct {
		name string
		sets []string
		want string
	}{
		{"default", nil, nodeNs},
		{"named", []string{"nodeNamespace=warm-readers"}, "warm-readers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := render(t, tc.sets...)
			nss := each[corev1.Namespace](t, objs, "Namespace")
			if len(nss) != 1 || nss[0].Name != tc.want {
				t.Fatalf("namespaces %v, want %s", nss, tc.want)
			}
			if got := nss[0].Labels["pod-security.kubernetes.io/enforce"]; got != "privileged" {
				t.Errorf("pod-security enforce = %q, want privileged: no lower level admits a hostPath volume", got)
			}
			for _, o := range objs {
				if o.GetNamespace() == tc.want && o.GetKind() != "Role" && o.GetKind() != "RoleBinding" {
					t.Errorf("%s %s is in %s, which should hold only its RBAC", o.GetKind(), o.GetName(), tc.want)
				}
			}
			for _, b := range each[rbacv1.RoleBinding](t, objs, "RoleBinding") {
				if b.Namespace != tc.want {
					continue
				}
				for _, s := range b.Subjects {
					if s.Kind != "ServiceAccount" || s.Namespace != release || (s.Name != agentSA && s.Name != "modelwarm-controller") {
						t.Errorf("rolebinding %s binds %+v in %s", b.Name, s, tc.want)
					}
				}
			}

			args := map[string][]string{}
			for _, d := range each[appsv1.DaemonSet](t, objs, "DaemonSet") {
				args[d.Name] = d.Spec.Template.Spec.Containers[0].Args
			}
			for _, d := range each[appsv1.Deployment](t, objs, "Deployment") {
				args[d.Name] = d.Spec.Template.Spec.Containers[0].Args
			}
			if !slices.Contains(args["modelwarm-agent"], "--namespace="+tc.want) {
				t.Errorf("agent args %q, want --namespace=%s", args["modelwarm-agent"], tc.want)
			}
			if !slices.Contains(args["modelwarm-controller"], "--node-namespace="+tc.want) {
				t.Errorf("controller args %q, want --node-namespace=%s", args["modelwarm-controller"], tc.want)
			}
		})
	}
	if _, err := helmTemplate(t, "nodeNamespace="+release); err == nil {
		t.Errorf("nodeNamespace=%s rendered, want it refused", release)
	}
}

// Pod Security must allow privileged pods in the node namespace, because only that level admits hostPath. A policy
// limits what the agent creates there to readers of its own store, on its own node.
func TestReaderPolicy(t *testing.T) {
	b, p := agentPolicy(t, render(t, "image.tag=v9", "agent.storeHostPath=/data/mw"), "modelwarm-readers", "", "pods", admissionv1.Create)
	if sel := b.MatchResources; sel == nil || sel.NamespaceSelector == nil || sel.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != nodeNs {
		t.Errorf("binding matches %+v, want the namespace %s", b.MatchResources, nodeNs)
	}
	for _, want := range []string{"ghcr.io/ruslanpylypiuk/llm-warmer/agent:v9", "/data/mw/revisions/", "authentication.kubernetes.io/node-name"} {
		if !strings.Contains(p, want) {
			t.Errorf("the policy does not check %q", want)
		}
	}
}

// The agent may delete pods in the node namespace, its finished readers. A policy keeps a stolen agent token to pods on
// its own node, so it cannot stop another node's readers.
func TestReaderDeletePolicy(t *testing.T) {
	b, p := agentPolicy(t, render(t), "modelwarm-reader-deletes", "", "pods", admissionv1.Delete)
	if sel := b.MatchResources; sel == nil || sel.NamespaceSelector == nil || sel.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != nodeNs {
		t.Errorf("binding matches %+v, want the namespace %s", b.MatchResources, nodeNs)
	}
	for _, want := range []string{"oldObject.spec.nodeName == variables.node", "authentication.kubernetes.io/node-name"} {
		if !strings.Contains(p, want) {
			t.Errorf("the policy does not check %q", want)
		}
	}
}

// Every agent may write NodeCache status, and a NodeCache is named after its node. A policy keeps a stolen agent token
// to its own node's NodeCache, so it cannot mark a revision Ready on another node, or keep one there by raising inUse.
// RBAC already keeps the agent from writing anything of a NodeCache but its status.
func TestNodeCacheStatusPolicy(t *testing.T) {
	objs := render(t)
	g := agentGrants(t, objs)
	for _, verb := range []string{"update", "patch"} {
		if !allowsIn(g, "modelwarm.io", "", "nodecaches/status", verb) {
			t.Errorf("the agent may not %s nodecaches/status", verb)
		}
	}
	for _, verb := range []string{"create", "update", "patch", "delete", "deletecollection"} {
		if allowsIn(g, "modelwarm.io", "", "nodecaches", verb) {
			t.Errorf("the agent may %s nodecaches", verb)
		}
	}
	b, p := agentPolicy(t, objs, "modelwarm-nodecache-status", "modelwarm.io", "nodecaches/status", admissionv1.Update)
	if b.MatchResources != nil && (b.MatchResources.NamespaceSelector != nil || b.MatchResources.ObjectSelector != nil) {
		t.Errorf("binding matches %+v, want every NodeCache", b.MatchResources)
	}
	for _, want := range []string{"object.metadata.name", "authentication.kubernetes.io/node-name"} {
		if !strings.Contains(p, want) {
			t.Errorf("the policy does not check %q", want)
		}
	}
}

// agentPolicy finds the policy name and the binding of the same name, checks that the binding denies, that the policy
// fails closed, matches op on resource in group, and applies only to the agent's service account, and returns the
// binding and the policy's variables and validations as one string.
func agentPolicy(t *testing.T, objs rendered, name, group, resource string, op admissionv1.OperationType) (admissionv1.ValidatingAdmissionPolicyBindingSpec, string) {
	t.Helper()
	var b *admissionv1.ValidatingAdmissionPolicyBinding
	for _, v := range each[admissionv1.ValidatingAdmissionPolicyBinding](t, objs, "ValidatingAdmissionPolicyBinding") {
		if v.Name == name {
			b = &v
		}
	}
	if b == nil {
		t.Fatalf("no policy binding %s", name)
	}
	if b.Spec.PolicyName != name {
		t.Errorf("binding %s names policy %s", name, b.Spec.PolicyName)
	}
	if !slices.Equal(b.Spec.ValidationActions, []admissionv1.ValidationAction{admissionv1.Deny}) {
		t.Errorf("validationActions %v, want [Deny]", b.Spec.ValidationActions)
	}
	var p *admissionv1.ValidatingAdmissionPolicy
	for _, v := range each[admissionv1.ValidatingAdmissionPolicy](t, objs, "ValidatingAdmissionPolicy") {
		if v.Name == name {
			p = &v
		}
	}
	if p == nil {
		t.Fatalf("no policy %s", name)
	}
	if fp := p.Spec.FailurePolicy; fp != nil && *fp != admissionv1.Fail {
		t.Errorf("failurePolicy %s, want Fail", *fp)
	}
	matched := false
	for _, r := range p.Spec.MatchConstraints.ResourceRules {
		matched = matched || (slices.Contains(r.APIGroups, group) && slices.Contains(r.Resources, resource) && slices.Contains(r.Operations, op))
	}
	if !matched {
		t.Errorf("policy %s does not match %s on %s: %+v", name, op, resource, p.Spec.MatchConstraints.ResourceRules)
	}
	var cel strings.Builder
	for _, c := range p.Spec.MatchConditions {
		cel.WriteString(c.Expression)
	}
	if !strings.Contains(cel.String(), "system:serviceaccount:"+release+":"+agentSA) {
		t.Errorf("match conditions %q, want them to name the agent's service account", cel.String())
	}
	cel.Reset()
	for _, v := range p.Spec.Variables {
		cel.WriteString(v.Expression)
	}
	for _, v := range p.Spec.Validations {
		cel.WriteString(v.Expression)
	}
	return b.Spec, cel.String()
}

// The compile cache is off by default. compileCache.enabled turns it on in the webhook and in the agent, which takes the
// volume's size in bytes. The webhook is called again after another webhook changes a pod, so the pod key it writes
// stays current. The controller takes the gate's timeout whether or not the cache is on.
func TestCompileCache(t *testing.T) {
	objs := render(t)
	hooks := each[admissionv1.MutatingWebhookConfiguration](t, objs, "MutatingWebhookConfiguration")
	if len(hooks) != 1 || len(hooks[0].Webhooks) != 1 {
		t.Fatalf("mutating webhooks %+v, want one with one webhook", hooks)
	}
	if p := hooks[0].Webhooks[0].ReinvocationPolicy; p == nil || *p != admissionv1.IfNeededReinvocationPolicy {
		t.Errorf("reinvocationPolicy %v, want IfNeeded", p)
	}
	for _, tc := range []struct {
		sets       []string
		controller string
		// agent is the agent's --compile-volume-bytes argument, "" for none.
		agent string
	}{
		{nil, "--compile-cache=false", ""},
		{[]string{"compileCache.enabled=true"}, "--compile-cache=true", "--compile-volume-bytes=1073741824"},
		{[]string{"compileCache.enabled=true", "compileCache.volumeBytes=67108864"}, "--compile-cache=true", "--compile-volume-bytes=67108864"},
	} {
		objs := render(t, tc.sets...)
		for _, d := range each[appsv1.Deployment](t, objs, "Deployment") {
			if d.Name == "modelwarm-controller" && !slices.Contains(d.Spec.Template.Spec.Containers[0].Args, tc.controller) {
				t.Errorf("%v: controller args %q, want %s", tc.sets, d.Spec.Template.Spec.Containers[0].Args, tc.controller)
			}
		}
		ds := each[appsv1.DaemonSet](t, objs, "DaemonSet")
		if len(ds) != 1 {
			t.Fatalf("%d DaemonSets, want the agent's", len(ds))
		}
		var got string
		for _, a := range ds[0].Spec.Template.Spec.Containers[0].Args {
			if strings.HasPrefix(a, "--compile-volume-bytes") {
				got = a
			}
		}
		if got != tc.agent {
			t.Errorf("%v: the agent's --compile-volume-bytes argument is %q, want %q", tc.sets, got, tc.agent)
		}
	}
	for sets, want := range map[string]string{"": "--compile-capture-timeout=30s", "compileCache.captureTimeout=45s": "--compile-capture-timeout=45s"} {
		var opts []string
		if sets != "" {
			opts = []string{sets}
		}
		for _, d := range each[appsv1.Deployment](t, render(t, opts...), "Deployment") {
			if d.Name == "modelwarm-controller" && !slices.Contains(d.Spec.Template.Spec.Containers[0].Args, want) {
				t.Errorf("%q: controller args %q, want %s", sets, d.Spec.Template.Spec.Containers[0].Args, want)
			}
		}
	}
}

// Placement leaves 20% of each node's store free by default, and placement.diskReservePercent sets the share, 0
// included, for a store on a filesystem of its own. The agent keeps 15% free on its own, below the reserve, so that
// nothing placement adds meets its floor, and agent.diskFloorPercent sets that share.
func TestDiskReserveAndFloor(t *testing.T) {
	for _, tc := range []struct {
		sets              []string
		controller, agent string
	}{
		{nil, "--disk-reserve-percent=20", "--disk-floor-percent=15"},
		{[]string{"placement.diskReservePercent=0", "agent.diskFloorPercent=0"}, "--disk-reserve-percent=0", "--disk-floor-percent=0"},
		{[]string{"placement.diskReservePercent=35", "agent.diskFloorPercent=34"}, "--disk-reserve-percent=35", "--disk-floor-percent=34"},
	} {
		objs := render(t, tc.sets...)
		var args []string
		for _, d := range each[appsv1.Deployment](t, objs, "Deployment") {
			if d.Name == "modelwarm-controller" {
				args = d.Spec.Template.Spec.Containers[0].Args
			}
		}
		if !slices.Contains(args, tc.controller) {
			t.Errorf("%v: controller args %q, want %s", tc.sets, args, tc.controller)
		}
		if ds := each[appsv1.DaemonSet](t, objs, "DaemonSet"); len(ds) != 1 || !slices.Contains(ds[0].Spec.Template.Spec.Containers[0].Args, tc.agent) {
			t.Errorf("%v: agent DaemonSets %d, want one with %s", tc.sets, len(ds), tc.agent)
		}
	}
	for _, sets := range [][]string{
		{"placement.diskReservePercent=0"},
		{"placement.diskReservePercent=15"},
		{"agent.diskFloorPercent=25"},
	} {
		if _, err := helmTemplate(t, sets...); err == nil || !strings.Contains(err.Error(), "agent.diskFloorPercent") {
			t.Errorf("%v: render err = %v, want it to name agent.diskFloorPercent, which meets the reserve", sets, err)
		}
	}
}
