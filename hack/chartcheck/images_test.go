package chartcheck

import (
	"bytes"
	"flag"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

var update = flag.Bool("update", false, "write testdata/modelwarm-readers-off.yaml from the chart as it renders now")

const readersOff = "testdata/modelwarm-readers-off.yaml"

// on is the oldest Kubernetes that image warming runs on: image volumes are on by default from 1.35.
const on = "1.35.0"

func readersPolicy(t *testing.T, objs rendered) []byte {
	t.Helper()
	for _, p := range each[admissionv1.ValidatingAdmissionPolicy](t, objs, "ValidatingAdmissionPolicy") {
		if p.Name == "modelwarm-readers" {
			b, err := yaml.Marshal(p.Spec)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
	}
	t.Fatal("no policy modelwarm-readers")
	return nil
}

// With image warming off the reader policy is the one the chart rendered before image warming, on every Kubernetes
// the chart supports: CEL that names a field an older API server lacks may not compile, and the policy fails closed,
// which would stop the weights reader too.
func TestReaderPolicyWithImageWarmingOff(t *testing.T) {
	sets := []string{"image.tag=golden"}
	got := readersPolicy(t, renderOn(t, "1.30.0", sets...))
	if *update {
		if err := os.WriteFile(readersOff, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(readersOff)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the modelwarm-readers policy with image warming off differs from %s:\n%s", readersOff, got)
	}
	if b := readersPolicy(t, renderOn(t, on, sets...)); !bytes.Equal(b, want) {
		t.Errorf("the modelwarm-readers policy with image warming off depends on the Kubernetes version")
	}
	if strings.Contains(string(want), "volumes[0].image") {
		t.Errorf("%s names the image volume field: it must hold the policy as image warming off renders it", readersOff)
	}
}

// With image warming on the policy also admits the pull reader: one image volume pinned by digest, the agent image
// running warm --image=/image as a user other than root.
func TestReaderPolicyWithImageWarmingOn(t *testing.T) {
	b, p := agentPolicy(t, renderOn(t, on, "imageWarm.enabled=true", "agent.storeHostPath=/data/mw"), "modelwarm-readers", "", "pods", admissionv1.Create)
	if sel := b.MatchResources; sel == nil || sel.NamespaceSelector == nil || sel.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != nodeNs {
		t.Errorf("binding matches %+v, want the namespace %s", b.MatchResources, nodeNs)
	}
	for _, want := range []string{
		"/data/mw/revisions/", "authentication.kubernetes.io/node-name",
		"size(object.spec.volumes) == 1 && has(object.spec.volumes[0].image)",
		`@sha256:[0-9a-f]{64}$`,
		"object.spec.containers[0].args == ['warm', '--image=/image']",
		"object.spec.securityContext.runAsUser != 0",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("the policy does not check %q", want)
		}
	}
}

// Turning image warming on grants the agent and the controller nothing: the agent creates pull readers with the
// rights it has for weights readers.
func TestImageWarmingGrantsNothing(t *testing.T) {
	for _, mode := range [][]string{nil, {"mirror.bucket=mirror"}} {
		off := renderOn(t, on, mode...)
		onObjs := renderOn(t, on, append(slices.Clone(mode), "imageWarm.enabled=true")...)
		if got, want := agentGrants(t, onObjs), agentGrants(t, off); !reflect.DeepEqual(got, want) {
			t.Errorf("%v: the agent's grants with image warming on:\n%+v\nwant\n%+v", mode, got, want)
		}
		for _, kind := range []string{"Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding"} {
			if got, want := names(onObjs, kind), names(off, kind); !slices.Equal(got, want) {
				t.Errorf("%v: %ss with image warming on %v, want %v", mode, kind, got, want)
			}
		}
		for _, o := range onObjs {
			if !strings.HasSuffix(o.GetKind(), "Role") && !strings.HasSuffix(o.GetKind(), "RoleBinding") {
				continue
			}
			for _, p := range off {
				if p.GetKind() == o.GetKind() && p.GetName() == o.GetName() && p.GetNamespace() == o.GetNamespace() &&
					!reflect.DeepEqual(p.Object["rules"], o.Object["rules"]) {
					t.Errorf("%v: %s %s has other rules with image warming on", mode, o.GetKind(), o.GetName())
				}
			}
		}
	}
}

func names(objs rendered, kind string) []string {
	var out []string
	for _, o := range objs {
		if o.GetKind() == kind {
			out = append(out, o.GetNamespace()+"/"+o.GetName())
		}
	}
	return out
}

// Below Kubernetes 1.35 image volumes are off unless a feature gate turns them on, so the chart refuses to render
// image warming there, rather than have every pull fail at its deadline.
func TestImageWarmingNeedsKubernetes135(t *testing.T) {
	for _, kube := range []string{"1.30.0", "1.34.5"} {
		if _, err := helmTemplateOn(t, kube, "imageWarm.enabled=true"); err == nil || !strings.Contains(err.Error(), "imageWarm.enabled needs Kubernetes 1.35") ||
			!strings.Contains(err.Error(), "pass --kube-version") {
			t.Errorf("%s: render err = %v, want a refusal that names imageWarm.enabled, 1.35 and --kube-version", kube, err)
		}
		renderOn(t, kube)
	}
	for _, kube := range []string{on, "1.37.1", "v1.35.2-eks-1a2b3c4", "v1.36.0+k3s1"} {
		renderOn(t, kube, "imageWarm.enabled=true")
	}
}

// The switch reaches the controller, which lists images only when it is on, and the agent, which takes the pull
// deadline.
func TestImageWarmingFlags(t *testing.T) {
	for _, tc := range []struct {
		sets              []string
		controller, agent string
	}{
		{nil, "--image-warm=false", ""},
		{[]string{"imageWarm.enabled=true"}, "--image-warm=true", "--image-pull-deadline=15m"},
		{[]string{"imageWarm.enabled=true", "imageWarm.pullDeadline=5m"}, "--image-warm=true", "--image-pull-deadline=5m"},
	} {
		objs := renderOn(t, on, tc.sets...)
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
			if strings.HasPrefix(a, "--image-pull-deadline") {
				got = a
			}
		}
		if got != tc.agent {
			t.Errorf("%v: the agent's --image-pull-deadline argument is %q, want %q", tc.sets, got, tc.agent)
		}
	}
}
