package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart/collect"
)

// podArgs are the flags and the pod that coldstart and explain both take.
type podArgs struct {
	namespace, container, engine, output, name string
}

func parsePodArgs(cmd string, args []string, outputs ...string) (podArgs, error) {
	var a podArgs
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.StringVar(&a.namespace, "n", "", "namespace (default: from kubeconfig)")
	fs.StringVar(&a.container, "container", "", "container (default: the first that runs a known engine, or the first)")
	fs.StringVar(&a.engine, "engine", "auto", "auto, vllm or none")
	fs.StringVar(&a.output, "o", outputs[0], strings.Join(outputs, " or "))
	if err := fs.Parse(args); err != nil {
		return a, err
	}
	if fs.NArg() != 1 || !strings.HasPrefix(fs.Arg(0), "pod/") {
		return a, fmt.Errorf("want exactly one pod/<name>, got %q", fs.Args())
	}
	a.name = strings.TrimPrefix(fs.Arg(0), "pod/")
	return a, nil
}

// connect reads the kubeconfig as kubectl does, and fills in the namespace from its context when -n was not given.
func connect(a *podArgs) (*rest.Config, error) {
	cfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
	if a.namespace == "" {
		ns, _, err := cfg.Namespace()
		if err != nil {
			return nil, err
		}
		a.namespace = ns
	}
	return cfg.ClientConfig()
}

func runColdstart(args []string, stdout io.Writer) error {
	a, err := parsePodArgs("coldstart", args, "table", "json")
	if err != nil {
		return err
	}
	cfg, err := connect(&a)
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	in, err := input(ctx, cs, a.namespace, a.name, a.container, a.engine)
	if err != nil {
		return err
	}
	tl, err := coldstart.Build(in)
	if err != nil {
		return err
	}
	if a.output == "json" {
		return printJSON(stdout, tl)
	}
	printTable(stdout, tl)
	return nil
}

func input(ctx context.Context, cs kubernetes.Interface, ns, name, container, engine string) (coldstart.Input, error) {
	pod, err := cs.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return coldstart.Input{}, err
	}
	in := coldstart.Input{Pod: *pod}
	in.Container, in.Engine = pickEngine(&in.Pod, container, engine)
	if in.Events, err = collect.Events(ctx, cs, pod); err != nil {
		return in, err
	}
	if in.Engine != nil {
		in.Logs, err = collect.Logs(ctx, cs, pod, in.Container)
	}
	return in, err
}

// pickEngine is coldstart.PickEngine, unless --engine names one: "none" and unknown names give nil.
func pickEngine(pod *corev1.Pod, container, engine string) (string, coldstart.Engine) {
	c, e := coldstart.PickEngine(pod, container)
	if engine != "auto" {
		e = coldstart.Engines[engine]
	}
	return c, e
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printTable(w io.Writer, tl coldstart.Timeline) {
	fmt.Fprintf(w, "pod %s on %s, container %s\n", tl.Pod, tl.Node, tl.Container)
	fmt.Fprintf(w, "created %s, ready %s, total %s\n\n", tl.Created.Format(time.RFC3339), tl.Ready.Format(time.RFC3339), tl.Total.Round(time.Millisecond))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PHASE\tDURATION\tSHARE\tSOURCE")
	for _, p := range tl.Phases {
		share := 0.0
		if tl.Total > 0 {
			share = 100 * float64(p.Duration) / float64(tl.Total)
		}
		fmt.Fprintf(tw, "%s\t%s\t%.1f%%\t%s\n", p.Phase, p.Duration.Round(10*time.Millisecond), share, p.Source)
	}
	tw.Flush()
	for _, n := range tl.Notes {
		fmt.Fprintln(w, "note:", n)
	}
	fmt.Fprintln(w, "\nKubernetes timestamps have 1 s resolution; image pull and engine phases come from finer-grained messages.")
}
