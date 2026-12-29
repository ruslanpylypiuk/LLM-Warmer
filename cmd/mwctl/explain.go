package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart/collect"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/explain"
)

// maxWarmingNodes bounds the NodeCaches read for a pod that is not scheduled.
const maxWarmingNodes = 3

var (
	modelCaches = v1alpha1.GroupVersion.WithResource("modelcaches")
	nodeCaches  = v1alpha1.GroupVersion.WithResource("nodecaches")
)

func runExplain(args []string, stdout io.Writer) error {
	a, err := parsePodArgs("explain", args, "text", "json")
	if err != nil {
		return err
	}
	if a.output != "text" && a.output != "json" {
		return fmt.Errorf("-o %s: want text or json", a.output)
	}
	cfg, err := connect(&a)
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, err := gather(ctx, cs, dc, a, time.Now())
	if err != nil {
		return err
	}
	e := explain.Explain(f)
	if a.output == "json" {
		return printJSON(stdout, e)
	}
	e.WriteText(stdout)
	return nil
}

// gather reads what explain needs, and writes nothing. Only the pod must be readable: a read that fails, as for a user
// who may not read NodeCaches, becomes a note.
func gather(ctx context.Context, cs kubernetes.Interface, dc dynamic.Interface, a podArgs, now time.Time) (explain.Facts, error) {
	pod, err := cs.CoreV1().Pods(a.namespace).Get(ctx, a.name, metav1.GetOptions{})
	if err != nil {
		return explain.Facts{}, err
	}
	f := explain.Facts{Now: now, Pod: *pod}
	unread := func(what string, err error) { f.Unread = append(f.Unread, what+" not read: "+err.Error()) }
	var engine coldstart.Engine
	f.Container, engine = pickEngine(pod, a.container, a.engine)
	if f.Events, err = collect.Events(ctx, cs, pod); err != nil {
		unread("the pod's events", err)
	}
	if _, ready := coldstart.ReadyAt(pod); ready {
		in := coldstart.Input{Pod: *pod, Events: f.Events, Container: f.Container}
		if engine != nil {
			if in.Logs, err = collect.Logs(ctx, cs, pod, f.Container); err != nil {
				unread("the engine's log", err)
			} else {
				in.Engine = engine
			}
		}
		if tl, err := coldstart.Build(in); err != nil {
			f.Unread = append(f.Unread, "no timeline: "+err.Error())
		} else {
			f.Timeline = &tl
		}
	}
	if explain.UsesModel(pod) {
		gatherModelWarm(ctx, cs, dc, &f, unread)
	}
	return f, nil
}

// gatherModelWarm reads the pod's ModelCache, and the NodeCache of its node or, while it is not scheduled, of the
// warming nodes its cache selects.
func gatherModelWarm(ctx context.Context, cs kubernetes.Interface, dc dynamic.Interface, f *explain.Facts, unread func(string, error)) {
	const notInstalled = "ModelWarm is not installed: the API server serves no modelwarm.io/v1alpha1 resources"
	pod := &f.Pod
	if name := pod.Annotations[v1alpha1.CacheAnnotation]; name != "" {
		var mc v1alpha1.ModelCache
		err := get(ctx, dc.Resource(modelCaches).Namespace(pod.Namespace), name, &mc)
		switch {
		case err == nil:
			f.Cache = &mc
		case noResource(err):
			f.Unread = append(f.Unread, notInstalled)
			return
		case apierrors.IsNotFound(err):
			f.Unread = append(f.Unread, fmt.Sprintf("ModelCache %s/%s does not exist", pod.Namespace, name))
		default:
			unread("ModelCache "+pod.Namespace+"/"+name, err)
		}
	}
	nodes := []string{pod.Spec.NodeName}
	if pod.Spec.NodeName == "" {
		if f.Cache == nil {
			return
		}
		list, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{
			LabelSelector: labels.SelectorFromSet(f.Cache.Spec.Placement.NodeSelector).String(),
		})
		if err != nil {
			unread("the nodes ModelCache "+f.Cache.Name+" selects", err)
			return
		}
		f.Nodes = list.Items
		nodes = nil
		for _, n := range f.Nodes {
			if len(nodes) < maxWarmingNodes && slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == explain.WarmingTaint }) {
				nodes = append(nodes, n.Name)
			}
		}
	}
	for _, node := range nodes {
		var nc v1alpha1.NodeCache
		err := get(ctx, dc.Resource(nodeCaches), node, &nc)
		switch {
		case err == nil:
			f.NodeCaches = append(f.NodeCaches, nc)
		case noResource(err):
			f.Unread = append(f.Unread, notInstalled)
			return
		case !apierrors.IsNotFound(err):
			unread("NodeCache "+node, err)
		}
	}
	if pod.Spec.NodeName == "" {
		return
	}
	// The agent records them on the cluster-scoped NodeCache, so they are in the default namespace.
	events, err := cs.CoreV1().Events(metav1.NamespaceDefault).List(ctx, metav1.ListOptions{
		FieldSelector: fields.Set{"involvedObject.kind": "NodeCache", "involvedObject.name": pod.Spec.NodeName}.String(),
	})
	if err != nil {
		unread("the events of NodeCache "+pod.Spec.NodeName, err)
		return
	}
	f.NodeEvents = events.Items
}

func get(ctx context.Context, r dynamic.ResourceInterface, name string, into any) error {
	u, err := r.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), into)
}

// noResource tells a resource the API server does not serve, as when ModelWarm's CRDs are not installed, from an object
// that does not exist: only the second names the object.
func noResource(err error) bool {
	var s apierrors.APIStatus
	if !apierrors.IsNotFound(err) || !errors.As(err, &s) {
		return false
	}
	d := s.Status().Details
	return d == nil || d.Name == ""
}
