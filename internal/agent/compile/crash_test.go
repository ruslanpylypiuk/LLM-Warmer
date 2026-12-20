package compile

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const (
	crashRootEnv    = "MODELWARM_COMPILE_CRASH_ROOT"
	crashVolumesEnv = "MODELWARM_COMPILE_CRASH_VOLUMES"
	crashRuns       = 60
)

// crashVolume is a volume of n files under both captured subtrees, different for each seed.
func crashVolume(seed, n int) map[string]string {
	files := map[string]string{}
	for i := range n {
		files[fmt.Sprintf("triton/K%d/kernel-%d.cubin", i%7, i)] = strings.Repeat(fmt.Sprint(seed, i), 100+i)
		files[fmt.Sprintf("vllm/torch_compile_cache/h/rank_0_0/inductor_cache/%02d/fx%d", i%5, i)] = fmt.Sprint(seed, "graph", i)
	}
	return files
}

// TestCompileCrashChild is the process TestCompileCrashLeavesNoMarkedTreeWithMissingFiles kills. It captures two
// volumes and prunes both, over and over, until killed.
func TestCompileCrashChild(t *testing.T) {
	root := os.Getenv(crashRootEnv)
	if root == "" {
		t.Skip("helper process for TestCompileCrashLeavesNoMarkedTreeWithMissingFiles")
	}
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	s, err := Open(root)
	if err != nil {
		fail(err)
	}
	// Slow enough that kills land between the files of a capture.
	afterCopy = func(string) { time.Sleep(100 * time.Microsecond) }
	fmt.Println("ready")
	for {
		for v := range strings.SplitSeq(os.Getenv(crashVolumesEnv), ":") {
			if _, err := capture(s, v); err != nil {
				fail(err)
			}
		}
		if _, err := s.Prune(func(string) bool { return false }); err != nil {
			fail(err)
		}
	}
}

func TestCompileCrashLeavesNoMarkedTreeWithMissingFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("re-executes the test binary many times")
	}
	root := t.TempDir()
	volumes := []string{newVolume(t, crashVolume(1, 60)), newVolume(t, crashVolume(2, 40))}
	rng := rand.New(rand.NewPCG(3, 4))
	seen := map[string]int{}
	for i := range crashRuns {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCompileCrashChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), crashRootEnv+"="+root, crashVolumesEnv+"="+strings.Join(volumes, ":"))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(stdout).ReadString('\n'); line != "ready\n" {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("run %d: child did not start (%q, %v): %s", i, line, err, stderr.String())
		}
		time.Sleep(rng.N(150 * time.Millisecond))
		_ = cmd.Process.Kill()
		err = cmd.Wait()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() {
			t.Fatalf("run %d: child exited on its own (%v): %s", i, err, stderr.String())
		}
		entries, err := os.ReadDir(filepath.Join(root, "compile"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			switch dir := filepath.Join(root, "compile", e.Name()); {
			case strings.HasPrefix(e.Name(), tmpPrefix):
				seen["tmp dir"]++
			case markedTree(t, dir):
				seen["marked tree"]++
			default:
				seen["tree without marker"]++
			}
		}
		if t.Failed() {
			t.Fatalf("run %d: a marker lies", i)
		}
	}
	t.Logf("crash states over %d runs: %v", crashRuns, seen)

	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prune(func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	wantNothing(t, s)
}

// markedTree reports whether dir holds a marker that names a digest, and checks that its manifest then has that digest
// and that its tree holds exactly the manifest's files, with their sizes and digests.
func markedTree(t *testing.T, dir string) bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, markerName))
	if err != nil {
		return false
	}
	want, err := manifest.ParseDigest(string(b))
	if err != nil {
		return false
	}
	lines, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		t.Errorf("%s is marked and has no manifest: %v", dir, err)
		return true
	}
	m, err := parseManifest(lines)
	if err != nil || m.Digest() != want {
		t.Errorf("%s is marked %s and its manifest is %v (%v)", dir, want, m.Digest(), err)
		return true
	}
	files := map[string]manifest.File{}
	for _, f := range m.Files() {
		files[f.Path] = f
	}
	tree := filepath.Join(dir, treeDir)
	err = filepath.WalkDir(tree, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(tree, p)
		f, ok := files[filepath.ToSlash(rel)]
		delete(files, filepath.ToSlash(rel))
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		h := manifest.SHA256.NewHasher(0)
		h.Write(b)
		if !ok || int64(len(b)) != f.Size || h.Digest() != f.Digest {
			t.Errorf("%s is marked and holds %s, which its manifest does not list as it is", dir, rel)
		}
		return nil
	})
	if err != nil {
		t.Errorf("%s: %v", dir, err)
	}
	if len(files) != 0 {
		t.Errorf("%s is marked and misses %d of its files", dir, len(files))
	}
	return true
}
