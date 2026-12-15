package store

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/dir"
)

const (
	crashRootEnv = "MODELWARM_CRASH_ROOT"
	crashSrcEnv  = "MODELWARM_CRASH_SRC"
	crashChunk   = 128 << 10
	crashRuns    = 200
)

// crashFixture is two revisions that share one blob, with multi-chunk, single-chunk, tiny and empty files.
func crashFixture() (a, b map[string][]byte) {
	shared := randBytes(20, 1<<20)
	a = map[string][]byte{
		"model-1.safetensors": randBytes(21, 1500<<10),
		"model-2.safetensors": randBytes(22, 600<<10),
		"config.json":         randBytes(23, 700),
		"empty":               {},
		"shared.bin":          shared,
	}
	b = map[string][]byte{
		"other.safetensors": randBytes(24, 800<<10),
		"sub/shared.bin":    shared,
		"sub/tok.txt":       randBytes(25, 3000),
	}
	return a, b
}

type slowSource struct {
	src   source.Source
	delay time.Duration
}

func (s slowSource) Open(ctx context.Context, f manifest.File, off, n int64) (io.ReadCloser, error) {
	rc, err := s.src.Open(ctx, f, off, n)
	if err != nil {
		return nil, err
	}
	return slowReader{rc, s.delay}, nil
}

type slowReader struct {
	io.ReadCloser
	delay time.Duration
}

func (r slowReader) Read(p []byte) (int, error) {
	time.Sleep(r.delay)
	return r.ReadCloser.Read(p[:min(len(p), 16<<10)])
}

// TestCrashChild is the process TestCrashConverges kills. It cycles Ensure and Remove until killed.
func TestCrashChild(t *testing.T) {
	root := os.Getenv(crashRootEnv)
	if root == "" {
		t.Skip("helper process for TestCrashConverges")
	}
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	a, b := crashFixture()
	mA, mB := manifestOf(t, a), manifestOf(t, b)
	s, err := Open(root)
	if err != nil {
		fail(err)
	}
	fmt.Println("ready")
	src := slowSource{dir.New(os.Getenv(crashSrcEnv)), 200 * time.Microsecond}
	o := EnsureOptions{Workers: 4, ChunkSize: crashChunk}
	ra, rb := rev(t, "a"), rev(t, "b")
	for {
		for _, err := range []error{
			s.Ensure(context.Background(), ra, mA, src, o),
			s.Ensure(context.Background(), rb, mB, src, o),
			s.Remove(ra, nil),
			s.Remove(rb, nil),
		} {
			if err != nil {
				fail(err)
			}
		}
	}
}

func TestCrashConverges(t *testing.T) {
	if testing.Short() {
		t.Skip("re-executes the test binary many times")
	}
	root, src := t.TempDir(), t.TempDir()
	a, b := crashFixture()
	mA, mB := writeSource(t, src, a), writeSource(t, src, b)
	revs := []struct {
		name  manifest.RevisionName
		m     manifest.Manifest
		files map[string][]byte
	}{{rev(t, "a"), mA, a}, {rev(t, "b"), mB, b}}

	rng := rand.New(rand.NewPCG(1, 2))
	// seen counts the crash states the kills left behind, to show they land mid-write and mid-remove.
	seen := map[string]int{}
	for i := range crashRuns {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCrashChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), crashRootEnv+"="+root, crashSrcEnv+"="+src)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if rng.IntN(10) == 0 {
			// Sometimes kill early, while Open may still be recovering from the previous kill.
			time.Sleep(rng.N(30 * time.Millisecond))
		} else {
			if line, err := bufio.NewReader(stdout).ReadString('\n'); line != "ready\n" {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("run %d: child did not start (%q, %v): %s", i, line, err, stderr.String())
			}
			time.Sleep(rng.N(400 * time.Millisecond))
		}
		_ = cmd.Process.Kill()
		err = cmd.Wait()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() {
			t.Fatalf("run %d: child exited on its own (%v): %s", i, err, stderr.String())
		}
		// Invariants that must hold at every crash point: blobs are verified, and a marker never lies.
		verifyBlobs(t, root)
		for _, r := range revs {
			revDir := filepath.Join(root, "revisions", r.name.String())
			if d, _ := readMarker(revDir); d == r.m.Digest() {
				seen["complete revision"]++
				assertTree(t, revDir, r.files)
			} else if _, err := os.Stat(revDir); err == nil {
				seen["incomplete revision"]++
			}
		}
		tmp, _ := os.ReadDir(filepath.Join(root, "tmp"))
		for _, e := range tmp {
			chunks, _ := filepath.Glob(filepath.Join(root, "tmp", e.Name(), "*.done"))
			switch {
			case strings.HasPrefix(e.Name(), "trash-"):
				seen["revision in trash"]++
			case len(chunks) > 0:
				seen["blob with done chunks"]++
			default:
				seen["blob started, no chunk done"]++
			}
		}
		if t.Failed() {
			t.Fatalf("run %d: invariant broken", i)
		}
	}
	t.Logf("crash states over %d runs: %v", crashRuns, seen)

	s := open(t, root)
	for _, r := range revs {
		if err := s.Ensure(context.Background(), r.name, r.m, dir.New(src), opts()); err != nil {
			t.Fatalf("converging Ensure(%s): %v", r.name, err)
		}
		assertRevision(t, s, r.name, r.files)
	}
	verifyBlobs(t, root)
	if n := blobCount(t, root); n != 7 {
		t.Errorf("%d blobs after convergence, want 7", n)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Errorf("tmp holds %d entries after convergence, want 0", len(entries))
	}
	for _, r := range revs {
		if err := s.Remove(r.name, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := blobCount(t, root); n != 0 {
		t.Errorf("%d blobs after removing everything, want 0", n)
	}
}

// verifyBlobs hashes every committed blob and checks it against its name.
func verifyBlobs(t *testing.T, root string) {
	t.Helper()
	blobs := filepath.Join(root, "blobs")
	err := filepath.WalkDir(blobs, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(blobs, p)
		d, err := manifest.ParseDigest(filepath.Dir(filepath.Dir(rel)) + ":" + filepath.Base(rel))
		if err != nil {
			t.Errorf("unexpected file in blobs/: %s", rel)
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Error(err)
			return nil
		}
		h := d.Alg().NewHasher(int64(len(b)))
		h.Write(b)
		if h.Digest() != d {
			t.Errorf("blob %s holds content with digest %s", rel, h.Digest())
		}
		return nil
	})
	if err != nil {
		t.Error(err)
	}
}

// assertTree checks that dir holds exactly files, plus the marker.
func assertTree(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	seen := 0
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == completeName {
			return nil
		}
		want, ok := files[rel]
		if b, err := os.ReadFile(p); !ok || err != nil || !bytes.Equal(b, want) {
			t.Errorf("complete revision %s: %s is wrong (expected %v, err %v)", filepath.Base(dir), rel, ok, err)
		}
		seen++
		return nil
	})
	if err != nil {
		t.Error(err)
	}
	if seen != len(files) {
		t.Errorf("complete revision %s holds %d files, want %d", filepath.Base(dir), seen, len(files))
	}
}
