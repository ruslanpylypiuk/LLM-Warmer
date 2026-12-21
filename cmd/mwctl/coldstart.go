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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart/collect"
)

func runColdstart(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("coldstart", flag.ContinueOnError)
	namespace := fs.String("n", "", "namespace (default: from kubeconfig)")
	container := fs.String("container", "", "container (default: the first that runs a known engine, or the first)")
	engine := fs.String("engine", "auto", "auto, vllm or none")
	output := fs.String("o", "table", "table or json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || !strings.HasPrefix(fs.Arg(0), "pod/") {
		return fmt.Errorf("want exactly one pod/<name>, got %q", fs.Args())
	}
	name := strings.TrimPrefix(fs.Arg(0), "pod/")

	cfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
	if *namespace == "" {
		ns, _, err := cfg.Namespace()
		if err != nil {
			return err
		}
		*namespace = ns
	}
	rest, err := cfg.ClientConfig()
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(rest)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	in, err := input(ctx, cs, *namespace, name, *container, *engine)
	if err != nil {
		return err
	}
	tl, err := coldstart.Build(in)
	if err != nil {
		return err
	}
	if *output == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(tl)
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
	in.Container, in.Engine = coldstart.PickEngine(pod, container)
	if engine != "auto" {
		in.Engine = coldstart.Engines[engine] // "none" and unknown names give nil
	}
	if in.Events, err = collect.Events(ctx, cs, pod); err != nil {
		return in, err
	}
	if in.Engine != nil {
		in.Logs, err = collect.Logs(ctx, cs, pod, in.Container)
	}
	return in, err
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
