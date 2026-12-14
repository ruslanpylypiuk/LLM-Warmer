package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
)

func runColdstart(args []string) error {
	fs := flag.NewFlagSet("coldstart", flag.ContinueOnError)
	namespace := fs.String("n", "", "namespace (default: from kubeconfig)")
	container := fs.String("container", "", "container (default: the first)")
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
	in, err := fetch(ctx, cs, *namespace, name, *container, *engine)
	if err != nil {
		return err
	}
	tl, err := coldstart.Build(in)
	if err != nil {
		return err
	}
	if *output == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(tl)
	}
	printTable(os.Stdout, tl)
	return nil
}

func fetch(ctx context.Context, cs kubernetes.Interface, ns, name, container, engine string) (coldstart.Input, error) {
	pod, err := cs.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return coldstart.Input{}, err
	}
	in := coldstart.Input{Pod: *pod, Container: container}
	if in.Container == "" && len(pod.Spec.Containers) > 0 {
		in.Container = pod.Spec.Containers[0].Name
	}

	events, err := cs.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("involvedObject.uid", string(pod.UID)).String(),
	})
	if err != nil {
		return in, fmt.Errorf("list events: %w", err)
	}
	in.Events = events.Items

	in.Engine = pickEngine(engine, *pod, in.Container)
	if in.Engine == nil {
		return in, nil
	}
	// The first run's logs hold the cold start; after a restart they are in Previous.
	previous := false
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == in.Container && s.RestartCount > 0 {
			previous = true
		}
	}
	stream, err := cs.CoreV1().Pods(ns).GetLogs(name, &corev1.PodLogOptions{Container: in.Container, Timestamps: true, Previous: previous}).Stream(ctx)
	if err != nil {
		return in, fmt.Errorf("logs: %w", err)
	}
	defer stream.Close()
	in.Logs, err = parseLogs(stream)
	return in, err
}

func pickEngine(flagValue string, pod corev1.Pod, container string) coldstart.Engine {
	if flagValue != "auto" {
		return coldstart.Engines[flagValue] // "none" and unknown names give nil
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == container && strings.Contains(c.Image, "vllm") {
			return coldstart.VLLM
		}
	}
	return nil
}

// parseLogs reads "kubectl logs --timestamps" lines: "<RFC3339Nano> <text>".
func parseLogs(r io.Reader) ([]coldstart.LogLine, error) {
	var out []coldstart.LogLine
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		ts, text, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			continue
		}
		out = append(out, coldstart.LogLine{Time: t, Text: text})
	}
	return out, sc.Err()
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
