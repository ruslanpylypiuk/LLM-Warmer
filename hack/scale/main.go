// Command scale runs ModelWarm's controller at PLAN.md's scale envelope on a kind cluster whose nodes are KWOK nodes:
// Node objects with no kubelet behind them. hub is a fake Hugging Face endpoint the controller resolves against, so the
// resolver is real and the Hub is never called. run plays every node's agent and the user, and records what it sees.
// heap measures the memory a controller's cache takes for a cluster's Nodes and NodeCaches. hack/scale/run.sh builds
// the cluster and drives it.
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: scale hub|run|heap [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "hub":
		err = hubMain(os.Args[2:])
	case "run":
		err = runMain(os.Args[2:])
	case "heap":
		err = heapMain(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q, want hub, run or heap", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "scale:", err)
		os.Exit(1)
	}
}
