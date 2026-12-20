// Package nvidia reads the node's GPU models and NVIDIA driver major version, the node's part of a compile cache's
// key, from the files the NVIDIA kernel module publishes under /proc/driver/nvidia.
package nvidia

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// Dir is where the NVIDIA kernel module publishes its files. The privileged agent container sees the node's, with no
// GPU request (CC0 check 10 in docs/baseline.md).
const Dir = "/proc/driver/nvidia"

var (
	model  = regexp.MustCompile(v1alpha1.GPUModelPattern)
	major  = regexp.MustCompile(v1alpha1.DriverMajorPattern)
	semver = regexp.MustCompile(`^([0-9]+)\.[0-9]+(\.[0-9]+)?$`)
)

// Read reads the node's GPUs from dir, which is Dir outside tests: the driver version from dir/version, and a model
// from each dir/gpus/<PCI address>/information. It returns nil and no error when the node has no NVIDIA driver, and
// an error when the files are there but unreadable, or hold what status.gpu cannot take.
func Read(dir string) (*v1alpha1.NodeGPU, error) {
	version, err := os.ReadFile(filepath.Join(dir, "version"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	gpus, err := os.ReadDir(filepath.Join(dir, "gpus"))
	if err != nil {
		return nil, err
	}
	infos := make([][]byte, 0, len(gpus))
	for _, g := range gpus {
		// One unreadable GPU fails the read, so the set never depends on which file a pass could open.
		b, err := os.ReadFile(filepath.Join(dir, "gpus", g.Name(), "information"))
		if err != nil {
			return nil, err
		}
		infos = append(infos, b)
	}
	gpu, err := Parse(version, infos)
	if err != nil {
		return nil, err
	}
	return &gpu, nil
}

// Parse reads the driver's major version from the NVRM line of version, and the Model line of each GPU's
// information, into the sorted, deduplicated set status.gpu holds. It fails on anything status.gpu's bounds refuse.
func Parse(version []byte, information [][]byte) (v1alpha1.NodeGPU, error) {
	driver, err := driverMajor(version)
	if err != nil {
		return v1alpha1.NodeGPU{}, err
	}
	if len(information) == 0 {
		return v1alpha1.NodeGPU{}, errors.New("nvidia: the driver lists no GPU")
	}
	var models []string
	for _, info := range information {
		m, ok := field(info, "Model:")
		if !ok {
			return v1alpha1.NodeGPU{}, errors.New("nvidia: a GPU's information has no Model line")
		}
		if len(m) > v1alpha1.MaxGPUModelLength || !model.MatchString(m) {
			return v1alpha1.NodeGPU{}, fmt.Errorf("nvidia: GPU model %q is not up to %d printable ASCII characters", m, v1alpha1.MaxGPUModelLength)
		}
		models = append(models, m)
	}
	models = slices.Compact(slices.Sorted(slices.Values(models)))
	if len(models) > v1alpha1.MaxGPUModels {
		return v1alpha1.NodeGPU{}, fmt.Errorf("nvidia: the node has %d GPU models, more than the %d status.gpu holds", len(models), v1alpha1.MaxGPUModels)
	}
	return v1alpha1.NodeGPU{Models: models, DriverMajor: driver}, nil
}

// driverMajor finds the first word of the NVRM line shaped like a driver version, 570.86.15 or the older 390.144, and
// returns its major version. The words before it name the module and the architecture, and those after it the build.
func driverMajor(version []byte) (string, error) {
	line, ok := field(version, "NVRM version:")
	if !ok {
		return "", errors.New("nvidia: the version file has no NVRM line")
	}
	for w := range strings.FieldsSeq(line) {
		if m := semver.FindStringSubmatch(w); m != nil {
			if !major.MatchString(m[1]) {
				return "", fmt.Errorf("nvidia: driver %s has a major version status.gpu cannot take", w)
			}
			return m[1], nil
		}
	}
	return "", fmt.Errorf("nvidia: no driver version in %q", line)
}

// field returns the trimmed rest of the first line of b that starts with prefix.
func field(b []byte, prefix string) (string, bool) {
	s := bufio.NewScanner(bytes.NewReader(b))
	for s.Scan() {
		if rest, ok := strings.CutPrefix(s.Text(), prefix); ok {
			return strings.TrimSpace(rest), true
		}
	}
	return "", false
}
