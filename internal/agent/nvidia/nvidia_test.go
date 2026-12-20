package nvidia

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

// The two files as the agent read them on the baseline's g5.2xlarge (hack/baseline/results/cc0/nvidia-proc.txt).
const (
	openModule = "NVRM version: NVIDIA UNIX Open Kernel Module for x86_64  620.70.10  Release Build  (dvs-builder@U22-A24-27-2)  Sat Nov 14 01:30:56 UTC 2026\n" +
		"GCC version:  gcc version 13.3.0 (Ubuntu 13.3.0-6ubuntu2~24.04.1) \n"
	a10g = "Model: \t\t NVIDIA A10G\nIRQ:   \t\t 10\nGPU UUID: \t GPU-00000000-0000-0000-0000-000000000000\n" +
		"Video BIOS: \t 94.02.75.00.01\nBus Type: \t PCIe\nDMA Size: \t 47 bits\nDMA Mask: \t 0x7fffffffffff\n" +
		"Bus Location: \t 0000:00:1e.0\nDevice Minor: \t 0\nGPU Firmware: \t 620.70.10\nGPU Excluded:\t No\n"

	proprietaryModule = "NVRM version: NVIDIA UNIX x86_64 Kernel Module  535.129.03  Thu Oct 19 18:56:32 UTC 2023\n" +
		"GCC version:  gcc version 11.4.0 (Ubuntu 11.4.0-1ubuntu1~22.04) \n"
	armModule    = "NVRM version: NVIDIA UNIX Open Kernel Module for aarch64  570.124.06  Release Build  (dvs-builder@U16-I3-D08-1-2)  Wed Feb 26 01:46:23 UTC 2025\n"
	legacyModule = "NVRM version: NVIDIA UNIX x86_64 Kernel Module  390.144  Wed Jun  2 23:55:33 UTC 2021\n"
)

// information is a GPU's information file whose Model line says m.
func information(m string) string {
	return strings.Replace(a10g, "NVIDIA A10G", m, 1)
}

// proc writes a /proc/driver/nvidia: version, unless it is empty, and gpus/<address>/information for each entry of
// gpus, a GPU directory with no file for an empty entry.
func proc(t *testing.T, version string, gpus ...string) string {
	t.Helper()
	dir := t.TempDir()
	if version != "" {
		write(t, filepath.Join(dir, "version"), version)
		if err := os.Mkdir(filepath.Join(dir, "gpus"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for i, info := range gpus {
		gpu := filepath.Join(dir, "gpus", fmt.Sprintf("0000:%02x:00.0", i+0x10))
		if err := os.Mkdir(gpu, 0o755); err != nil {
			t.Fatal(err)
		}
		if info != "" {
			write(t, filepath.Join(gpu, "information"), info)
		}
	}
	return dir
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

func TestRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		gpus    []string
		want    v1alpha1.NodeGPU
	}{
		{"the baseline's A10G on the open module", openModule, []string{a10g},
			v1alpha1.NodeGPU{Models: []string{"NVIDIA A10G"}, DriverMajor: "620"}},
		{"eight GPUs of one model are one model", proprietaryModule, repeat(information("NVIDIA H100 80GB HBM3"), 8),
			v1alpha1.NodeGPU{Models: []string{"NVIDIA H100 80GB HBM3"}, DriverMajor: "535"}},
		{"several models are the sorted set", armModule,
			[]string{information("Tesla T4"), information("NVIDIA L4"), information("NVIDIA A100-SXM4-80GB"), information("NVIDIA L4")},
			v1alpha1.NodeGPU{Models: []string{"NVIDIA A100-SXM4-80GB", "NVIDIA L4", "Tesla T4"}, DriverMajor: "570"}},
		{"a driver version of two parts", legacyModule, []string{information("Tesla P100-PCIE-16GB")},
			v1alpha1.NodeGPU{Models: []string{"Tesla P100-PCIE-16GB"}, DriverMajor: "390"}},
		{"a vGPU profile, an unknown device and a long name are names like any other", openModule,
			[]string{information("GRID A100X-40C"), information("Graphics Device"), information("NVIDIA RTX 6000 Ada Generation")},
			v1alpha1.NodeGPU{Models: []string{"GRID A100X-40C", "Graphics Device", "NVIDIA RTX 6000 Ada Generation"}, DriverMajor: "620"}},
		{"spaces and tabs around a name are dropped, and those inside kept", openModule, []string{"Model:\t  NVIDIA  A10G \t\n"},
			v1alpha1.NodeGPU{Models: []string{"NVIDIA  A10G"}, DriverMajor: "620"}},
		{"the longest name and the most models status.gpu takes", openModule, []string{
			information(strings.Repeat("x", v1alpha1.MaxGPUModelLength)), information("m1"), information("m2"), information("m3"),
			information("m4"), information("m5"), information("m6"), information("m7"),
		}, v1alpha1.NodeGPU{
			Models: []string{"m1", "m2", "m3", "m4", "m5", "m6", "m7", strings.Repeat("x", v1alpha1.MaxGPUModelLength)}, DriverMajor: "620",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Read(proc(t, tc.version, tc.gpus...))
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || !reflect.DeepEqual(*got, tc.want) {
				t.Errorf("Read = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// With MIG on, the instances are in capabilities/, and gpus/ still lists the physical GPU by its model.
func TestReadIgnoresMIGInstances(t *testing.T) {
	dir := proc(t, openModule, information("NVIDIA A100-SXM4-40GB"))
	mig := filepath.Join(dir, "capabilities", "gpu0", "mig", "gi1", "ci0")
	if err := os.MkdirAll(mig, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(mig, "access"), "DeviceFileMinor: 12\nDeviceFileMode: 292\nDeviceFileModify: 1\n")
	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := (v1alpha1.NodeGPU{Models: []string{"NVIDIA A100-SXM4-40GB"}, DriverMajor: "620"}); got == nil || !reflect.DeepEqual(*got, want) {
		t.Errorf("Read = %+v, want %+v", got, want)
	}
}

func TestReadWithoutADriverIsNoGPU(t *testing.T) {
	for name, dir := range map[string]string{
		"no /proc/driver/nvidia": filepath.Join(t.TempDir(), "nvidia"),
		"no version file":        proc(t, ""),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := Read(dir); got != nil || err != nil {
				t.Errorf("Read = %+v, %v; want nil, nil", got, err)
			}
		})
	}
}

// Every input status.gpu cannot take is an error, so the agent leaves status.gpu out instead of failing its patch.
func TestReadRefusesWhatStatusCannotTake(t *testing.T) {
	nine := make([]string, v1alpha1.MaxGPUModels+1)
	for i := range nine {
		nine[i] = information(fmt.Sprintf("model %d", i))
	}
	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"no gpus directory", func() string {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "version"), openModule)
			return dir
		}()},
		{"no GPU", proc(t, openModule)},
		{"a GPU without its information file", proc(t, openModule, a10g, "")},
		{"information without a Model line", proc(t, openModule, "IRQ: 10\nBus Type: PCIe\n")},
		{"an empty model", proc(t, openModule, "Model: \t\t \n")},
		{"a model that is not ASCII", proc(t, openModule, information("NVIDIA GeForce RTX\u00a04090"))},
		{"a model with a control character", proc(t, openModule, information("NVIDIA\x07A10G"))},
		{"a model too long", proc(t, openModule, information(strings.Repeat("x", v1alpha1.MaxGPUModelLength+1)))},
		{"more models than status.gpu holds", proc(t, openModule, nine...)},
		{"a version file without an NVRM line", proc(t, "GCC version:  gcc version 13.3.0\n", a10g)},
		{"an NVRM line without a version", proc(t, "NVRM version: NVIDIA UNIX Open Kernel Module for x86_64  Release Build\n", a10g)},
		{"a major version of five digits", proc(t, "NVRM version: NVIDIA UNIX x86_64 Kernel Module  12345.10.1\n", a10g)},
		{"a major version with a leading zero", proc(t, "NVRM version: NVIDIA UNIX x86_64 Kernel Module  0570.86.15\n", a10g)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := Read(tc.dir); err == nil {
				t.Errorf("Read = %+v, want an error", got)
			}
		})
	}
}
