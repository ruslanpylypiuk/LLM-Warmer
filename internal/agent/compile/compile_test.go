package compile

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// volumeFiles is what vLLM and Triton leave in a volume, plus files outside the captured subtrees.
var volumeFiles = map[string]string{
	"vllm/torch_compile_cache/4b32bde3a8/rank_0_0/backbone/computation_graph.py":      "graph",
	"vllm/torch_compile_cache/4b32bde3a8/rank_0_0/inductor_cache/fxgraph/ab/fxabcdef": "compiled graph",
	"vllm/torch_compile_cache/4b32bde3a8/rank_0_0/inductor_cache/locks/k.lock":        "",
	"vllm/torch_compile_cache/4b32bde3a8/rank_0_0/inductor_cache/empty":               "",
	"triton/QWERTY/triton_poi_fused_0.cubin":                                          "cubin",
	"triton/QWERTY/__grp__triton_poi_fused_0.json":                                    "{}",
	"vllm/modelinfos/Qwen2ForCausalLM.json":                                           "not captured",
	"other":                                                                           "not captured",
}

// captured is the part of files a tree holds.
func captured(files map[string]string) map[string]string {
	out := map[string]string{}
	for p, c := range files {
		if strings.HasPrefix(p, "vllm/torch_compile_cache/") || strings.HasPrefix(p, "triton/") {
			out[p] = c
		}
	}
	return out
}

func writeFiles(t testing.TB, dir string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		f := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newVolume(t testing.TB, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, files)
	return dir
}

func open(t testing.TB) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// nameOf stands in for compilekey.Tree.Name: any name that holds the digest.
func nameOf(d manifest.Digest) string { return "cc-" + d.Hex()[:32] }

func capture(s *Store, volume string) (Captured, error) {
	root, err := os.Open(volume)
	if err != nil {
		return Captured{}, err
	}
	defer root.Close()
	return s.Capture(root, nameOf)
}

// readTree returns the files under dir, by slash-separated path.
func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// copyOf copies the tree name into a new directory, as into a new volume, and returns the directory.
func copyOf(t *testing.T, s *Store, name string, d manifest.Digest) (string, error) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	return dir, s.Copy(name, d, root)
}

// wantNothing checks that the store holds no tree and no tmp dir.
func wantNothing(t *testing.T, s *Store) {
	t.Helper()
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the store holds %v, want nothing", entries)
	}
}

func TestCaptureStoresTheSubtreesAsAMarkedTree(t *testing.T) {
	s := open(t)
	c, err := capture(s, newVolume(t, volumeFiles))
	if err != nil {
		t.Fatal(err)
	}
	want := captured(volumeFiles)
	if c.Name != nameOf(c.Manifest) || c.Files != len(want) || c.Bytes != int64(len("graphcompiled graphcubin{}")) {
		t.Errorf("captured %+v, want %d files of 26 bytes under the name of its digest", c, len(want))
	}
	if c.NewFiles != 4 {
		t.Errorf("newFiles = %d, want 4: empty files and locks do not count", c.NewFiles)
	}
	trees, err := s.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if len(trees) != 1 || trees[0] != (Tree{Name: c.Name, Manifest: c.Manifest, Bytes: c.Bytes}) {
		t.Errorf("scan = %+v, want the one tree with its marker", trees)
	}

	dir, err := copyOf(t, s, c.Name, c.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, dir); !maps.Equal(got, want) {
		t.Errorf("a copy of the tree holds %v, want %v", got, want)
	}
}

func TestCaptureOfTheSameFilesKeepsOneTree(t *testing.T) {
	s := open(t)
	a, err := capture(s, newVolume(t, volumeFiles))
	if err != nil {
		t.Fatal(err)
	}
	b, err := capture(s, newVolume(t, volumeFiles))
	if err != nil {
		t.Fatal(err)
	}
	trees, _ := s.Scan()
	if a != b || len(trees) != 1 {
		t.Errorf("two captures of the same files gave %+v and %+v, and %d trees; want one", a, b, len(trees))
	}
	entries, _ := os.ReadDir(s.dir)
	if len(entries) != 1 {
		t.Errorf("the store holds %v, want the tree alone", entries)
	}
}

func TestCaptureRefusals(t *testing.T) {
	triton := "triton/QWERTY/triton_poi_fused_0.cubin"
	for _, tc := range []struct {
		name  string
		files map[string]string
		// prepare changes the volume before the capture.
		prepare func(t *testing.T, volume string)
		// during runs after each file is copied.
		during func(t *testing.T, volume, rel string)
	}{
		{name: "a symlink to a file", prepare: func(t *testing.T, v string) {
			symlink(t, "/etc/passwd", filepath.Join(v, "triton", "QWERTY", "passwd"))
		}},
		{name: "a symlink to a directory", prepare: func(t *testing.T, v string) {
			symlink(t, "/etc", filepath.Join(v, "vllm", "torch_compile_cache", "4b32bde3a8", "etc"))
		}},
		{name: "a captured subtree that is a symlink", files: map[string]string{"x/a": "a"}, prepare: func(t *testing.T, v string) {
			symlink(t, filepath.Join(v, "x"), filepath.Join(v, "triton"))
		}},
		{name: "a named pipe", prepare: func(t *testing.T, v string) {
			if err := unix.Mkfifo(filepath.Join(v, "triton", "QWERTY", "fifo"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a setuid file", prepare: func(t *testing.T, v string) {
			if err := os.Chmod(filepath.Join(v, filepath.FromSlash(triton)), 0o755|fs.ModeSetuid); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a file written during the copy", during: func(t *testing.T, v, rel string) {
			if rel == triton {
				appendTo(t, filepath.Join(v, filepath.FromSlash(rel)), "more")
			}
		}},
		{name: "a file added during the walk", during: func(t *testing.T, v, rel string) {
			if rel == triton {
				appendTo(t, filepath.Join(v, "triton", "QWERTY", "new.cubin"), "new")
			}
		}},
		{name: "no non-empty file but a lock", files: map[string]string{"triton/a.lock": "held", "triton/empty": "", "vllm/x": "outside"}},
		{name: "no captured subtree", files: map[string]string{"vllm/modelinfos/m.json": "{}"}},
		{name: "more files than an entry may list", prepare: func(t *testing.T, v string) {
			for i := range 4096 {
				if err := os.WriteFile(filepath.Join(v, "triton", fmt.Sprintf("f%d", i)), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "a sparse file larger than the volume", prepare: func(t *testing.T, v string) {
			var st unix.Statfs_t
			if err := unix.Statfs(v, &st); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(filepath.Join(v, filepath.FromSlash(triton)), int64(st.Blocks)*int64(st.Bsize)+1); err != nil {
				t.Skipf("cannot make a sparse file past the filesystem's size here: %v", err)
			}
		}},
		{name: "a path past the bound", prepare: func(t *testing.T, v string) {
			// Made one directory at a time, since the whole path is longer than some systems take.
			fd, err := unix.Open(filepath.Join(v, "triton"), unix.O_RDONLY|unix.O_DIRECTORY, 0)
			for range 9 {
				if err != nil {
					t.Fatal(err)
				}
				name := strings.Repeat("d", 120)
				if err := unix.Mkdirat(fd, name, 0o755); err != nil {
					t.Fatal(err)
				}
				next, openErr := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
				unix.Close(fd)
				fd, err = next, openErr
			}
			if err != nil {
				t.Fatal(err)
			}
			f, err := unix.Openat(fd, "f", unix.O_WRONLY|unix.O_CREAT, 0o644)
			unix.Close(fd)
			if err != nil {
				t.Fatal(err)
			}
			_, err = unix.Write(f, []byte("x"))
			unix.Close(f)
			if err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := tc.files
			if files == nil {
				files = volumeFiles
			}
			v := newVolume(t, files)
			if tc.prepare != nil {
				tc.prepare(t, v)
			}
			if tc.during != nil {
				afterCopy = func(rel string) { tc.during(t, v, rel) }
				t.Cleanup(func() { afterCopy = func(string) {} })
			}
			s := open(t)
			c, err := capture(s, v)
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("capture = %+v, %v; want refused", c, err)
			}
			t.Log(err)
			wantNothing(t, s)
		})
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func appendTo(t *testing.T, name, s string) {
	t.Helper()
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestPruneDeletesWhatNoEntryOrRequestNamesAndWhatACrashLeft(t *testing.T) {
	s := open(t)
	listed, err := capture(s, newVolume(t, volumeFiles))
	if err != nil {
		t.Fatal(err)
	}
	unlisted, err := capture(s, newVolume(t, map[string]string{"triton/k": "other"}))
	if err != nil {
		t.Fatal(err)
	}
	unmarked, err := capture(s, newVolume(t, map[string]string{"triton/k": "third"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.dir, unmarked.Name, markerName)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.dir, "tmp-1234", "tree", "triton"), 0o700); err != nil {
		t.Fatal(err)
	}

	keep := map[string]bool{listed.Name: true, unmarked.Name: true}
	removed, err := s.Prune(func(name string) bool { return keep[name] })
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{unlisted.Name, unmarked.Name}; !sameSet(removed, want) {
		t.Errorf("removed %v, want %v", removed, want)
	}
	entries, _ := os.ReadDir(s.dir)
	if len(entries) != 1 || entries[0].Name() != listed.Name {
		t.Errorf("after prune the store holds %v, want %s alone", entries, listed.Name)
	}
	if _, err := copyOf(t, s, listed.Name, listed.Manifest); err != nil {
		t.Errorf("the listed tree no longer copies: %v", err)
	}
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

func TestCopyOpensTheVolumeToEveryUser(t *testing.T) {
	s := open(t)
	c, err := capture(s, newVolume(t, volumeFiles))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := copyOf(t, s, c.Name, c.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o666)
		if e.IsDir() {
			want = fs.ModeDir | 0o777
		}
		if fi.Mode() != want {
			t.Errorf("%s has mode %v, want %v", p, fi.Mode(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCopyFindsOnlyACompleteTreeOfThatDigest(t *testing.T) {
	s := open(t)
	c, err := capture(s, newVolume(t, volumeFiles))
	if err != nil {
		t.Fatal(err)
	}
	other, _ := manifest.ParseDigest("sha256:" + strings.Repeat("0", 64))
	for _, tc := range []struct {
		name string
		tree string
		d    manifest.Digest
	}{
		{"another digest", c.Name, other},
		{"no such tree", "cc-" + strings.Repeat("0", 32), c.Manifest},
		{"not a tree name", "../" + c.Name, c.Manifest},
	} {
		if dir, err := copyOf(t, s, tc.tree, tc.d); !errors.Is(err, ErrNotFound) || len(readTree(t, dir)) != 0 {
			t.Errorf("%s: copy err = %v, want ErrNotFound and nothing copied", tc.name, err)
		}
	}

	if err := s.Discard(c.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := copyOf(t, s, c.Name, c.Manifest); !errors.Is(err, ErrNotFound) {
		t.Errorf("copy of a discarded tree: err = %v, want ErrNotFound", err)
	}
	if trees, _ := s.Scan(); len(trees) != 1 || !trees[0].Manifest.IsZero() {
		t.Errorf("scan after discard = %+v, want the tree without its marker", trees)
	}
}

func TestNewFilesCountsWhatThePodWroteThatTheSeedDidNotHold(t *testing.T) {
	s := open(t)
	c, err := capture(s, newVolume(t, volumeFiles))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := copyOf(t, s, c.Name, c.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	count := func() int {
		t.Helper()
		root, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		n, err := s.NewFiles(c.Name, root)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// What a start on a good tree writes: a lock, an empty directory, and files beside the captured subtrees.
	writeFiles(t, dir, map[string]string{
		"vllm/torch_compile_cache/4b32bde3a8/rank_0_0/inductor_cache/locks/other.lock": "pid",
		"vllm/modelinfos/Qwen2ForCausalLM.json":                                        "{}",
		"vllm/dummy_cache/.keep":                                                       "",
		"triton/QWERTY/empty":                                                          "",
	})
	if n := count(); n != 0 {
		t.Errorf("a hit counts %d new files, want 0", n)
	}
	writeFiles(t, dir, map[string]string{"triton/NEW/k.cubin": "recompiled", "triton/QWERTY/triton_poi_fused_0.cubin": "rewritten"})
	if n := count(); n != 1 {
		t.Errorf("a stale start counts %d new files, want 1: only a path the seed did not hold is new", n)
	}

	if err := s.Discard(c.Name); err != nil {
		t.Fatal(err)
	}
	root, _ := os.Open(dir)
	defer root.Close()
	if _, err := s.NewFiles(c.Name, root); !errors.Is(err, ErrNotFound) {
		t.Errorf("new files against a discarded seed: err = %v, want ErrNotFound", err)
	}
}

func TestManifestFileHashesToTheMarker(t *testing.T) {
	s := open(t)
	c, err := capture(s, newVolume(t, volumeFiles))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.dir, c.Name, manifestName))
	if err != nil {
		t.Fatal(err)
	}
	h := manifest.SHA256.NewHasher(0)
	h.Write(b)
	marker, _ := os.ReadFile(filepath.Join(s.dir, c.Name, markerName))
	if h.Digest() != c.Manifest || !bytes.Equal(marker, []byte(c.Manifest.String())) {
		t.Errorf("manifest hashes to %s and the marker holds %q, want both %s", h.Digest(), marker, c.Manifest)
	}
}
