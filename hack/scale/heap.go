package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"

	corev1 "k8s.io/api/core/v1"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// heapMain reads a cluster's Nodes and NodeCaches, as `kubectl get -o json --show-managed-fields` writes them, and
// prints the Go heap they take decoded: as a controller's cache holds them, plus one deep copy of each, as a List from
// that cache makes, and without their managedFields, which a cache transform could drop.
func heapMain(args []string) error {
	fs := flag.NewFlagSet("heap", flag.ExitOnError)
	nodesFile := fs.String("nodes", "", "Nodes, as kubectl get nodes -o json --show-managed-fields writes them")
	ncsFile := fs.String("nodecaches", "", "NodeCaches, likewise")
	fs.Parse(args)
	if *nodesFile == "" || *ncsFile == "" {
		return fmt.Errorf("--nodes and --nodecaches are required")
	}
	base := heapInUse()
	var nodes corev1.NodeList
	var ncs v1alpha1.NodeCacheList
	if err := decodeFile(*nodesFile, &nodes); err != nil {
		return err
	}
	if err := decodeFile(*ncsFile, &ncs); err != nil {
		return err
	}
	mib := func(b uint64) float64 { return float64(b) / (1 << 20) }
	cached := heapInUse() - base
	fmt.Printf("%d Nodes and %d NodeCaches, decoded: %.0f MiB\n", len(nodes.Items), len(ncs.Items), mib(cached))
	func() {
		nc, n := ncs.DeepCopy(), nodes.DeepCopy()
		fmt.Printf("plus one deep copy of each list: %.0f MiB\n", mib(heapInUse()-base))
		runtime.KeepAlive(nc)
		runtime.KeepAlive(n)
	}()
	for i := range nodes.Items {
		nodes.Items[i].ManagedFields = nil
	}
	for i := range ncs.Items {
		ncs.Items[i].ManagedFields = nil
	}
	fmt.Printf("without managedFields: %.0f MiB\n", mib(heapInUse()-base))
	runtime.KeepAlive(&nodes)
	runtime.KeepAlive(&ncs)
	return nil
}

func decodeFile(path string, into any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapInuse
}
