// Command mwctl is the ModelWarm CLI.
package main

import (
	"fmt"
	"os"
)

var version = "dev"

const usage = `usage:
  mwctl coldstart [-n namespace] [--container c] [--engine auto|vllm|none] [-o table|json] pod/<name>
  mwctl explain [-n namespace] [--container c] [--engine auto|vllm|none] [-o text|json] pod/<name>
  mwctl version`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "coldstart":
		err = runColdstart(os.Args[2:], os.Stdout)
	case "explain":
		err = runExplain(os.Args[2:], os.Stdout)
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
