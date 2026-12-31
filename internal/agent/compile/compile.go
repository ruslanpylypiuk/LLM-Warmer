// Package compile keeps the node's compile cache trees (docs/decisions/0003-compile-cache.md). It stores the captured
// subtrees of a pod's compile cache volume as a tree, copies a tree into a new volume, and removes the trees that no
// entry or request names. It shares the store's filesystem and nothing else:
//
//	compile/cc-<32 hex>/tree/<path>   a tree's files, never mounted
//	compile/cc-<32 hex>/manifest      its file list: one "<digest> <size> <path>" line per file, in path order
//	compile/cc-<32 hex>/.complete     the manifest's digest, written last; a tree without it is never read
//	compile/tmp-<random>/             a capture being written, or a tree being removed
//
// Disk is the only state. A crash leaves at most a tree without its marker, or a tmp- dir, and Prune deletes both.
package compile

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// Subtrees are the directories of a volume that a tree holds: vLLM's compile cache and its model class inspections
// under VLLM_CACHE_ROOT, and TRITON_CACHE_DIR, as the webhook points vLLM at them (compileEnv in internal/webhook).
// Without its inspection file, vLLM starts a second Python process that imports the model's class. Nothing in a volume
// names its engine, so the list is the same for every volume.
var Subtrees = []string{"vllm/torch_compile_cache", "vllm/modelinfos", "triton"}

var (
	// ErrRefused wraps every error that comes from what a pod put in its volume, as against a failure on the node.
	ErrRefused = errors.New("refused")
	// ErrNotFound is returned for a tree that is not on disk with its marker.
	ErrNotFound = errors.New("compile: no complete tree of that name")
)

const (
	markerName   = ".complete"
	manifestName = "manifest"
	treeDir      = "tree"
	tmpPrefix    = "tmp-"
	// maxPath bounds a file's path in a tree. vLLM's and Triton's are under 300 bytes.
	maxPath = 1024
)

var treeName = regexp.MustCompile(`^cc-[0-9a-f]{32}$`)

// Store is the trees under one store root. Copy, Discard and NewFiles may run at any time. Capture and Prune must not
// run at the same time as each other.
type Store struct {
	dir string
	// locks holds a tree's name shared while it is read and exclusively while it is written or removed.
	locks keyedRWMutex
}

// Open returns the trees of the store at storeDir, creating their directory.
func Open(storeDir string) (*Store, error) {
	s := &Store{dir: filepath.Join(storeDir, "compile")}
	return s, os.MkdirAll(s.dir, 0o700)
}

// Tree is a tree on disk.
type Tree struct {
	Name string
	// Manifest is the digest its marker holds. It is zero when the tree has no marker, or one its manifest does not
	// match, and Prune then deletes it.
	Manifest manifest.Digest
	// Bytes is the size of its files, as its manifest lists them.
	Bytes int64
}

// Scan lists the trees on disk.
func (s *Store) Scan() ([]Tree, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []Tree
	for _, e := range entries {
		if !treeName.MatchString(e.Name()) {
			continue
		}
		t := Tree{Name: e.Name()}
		switch m, err := s.read(e.Name()); {
		case err == nil:
			t.Manifest, t.Bytes = m.Digest(), m.Size()
		case !errors.Is(err, ErrNotFound):
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// read returns the manifest of the complete tree name, or ErrNotFound.
func (s *Store) read(name string) (manifest.Manifest, error) {
	dir := filepath.Join(s.dir, name)
	b, err := os.ReadFile(filepath.Join(dir, markerName))
	if errors.Is(err, fs.ErrNotExist) {
		return manifest.Manifest{}, ErrNotFound
	}
	if err != nil {
		return manifest.Manifest{}, err
	}
	want, err := manifest.ParseDigest(string(b))
	if err != nil {
		return manifest.Manifest{}, ErrNotFound
	}
	lines, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		return manifest.Manifest{}, err
	}
	m, err := parseManifest(lines)
	if err != nil || m.Digest() != want {
		return manifest.Manifest{}, ErrNotFound
	}
	return m, nil
}

// encode writes m in the form manifest.Digest hashes, so the digest of the file is the manifest's.
func encode(m manifest.Manifest) []byte {
	var b bytes.Buffer
	for _, f := range m.Files() {
		fmt.Fprintf(&b, "%s %d %s\n", f.Digest, f.Size, f.Path)
	}
	return b.Bytes()
}

func parseManifest(b []byte) (manifest.Manifest, error) {
	var files []manifest.File
	for line := range strings.Lines(string(b)) {
		fields := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 3)
		if len(fields) != 3 {
			return manifest.Manifest{}, fmt.Errorf("compile: bad manifest line %q", line)
		}
		d, err := manifest.ParseDigest(fields[0])
		if err != nil {
			return manifest.Manifest{}, err
		}
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return manifest.Manifest{}, err
		}
		f, err := manifest.NewFile(fields[2], size, d)
		if err != nil {
			return manifest.Manifest{}, err
		}
		files = append(files, f)
	}
	return manifest.New(files)
}

// Captured is a tree that Capture stored.
type Captured struct {
	Name     string
	Manifest manifest.Digest
	Files    int
	Bytes    int64
	// NewFiles counts its non-empty files other than *.lock.
	NewFiles int
}

// afterCopy runs after each file's bytes are copied, before the file is checked for a change. Tests write to it.
var afterCopy = func(string) {}

// Capture stores the captured subtrees of the volume whose root directory is open as volume, as the tree that name
// gives for the manifest's digest. It refuses the volume, with an error that wraps ErrRefused, for the reasons walk
// gives, for a file that changed while it was copied, for files that hold more bytes than the volume's filesystem, and
// when no file is non-empty other than a *.lock. A tree of the same name already on disk is kept.
//
// The tree is written into a tmp- dir, every file and directory synced once, renamed to its name, and marked last.
func (s *Store) Capture(volume *os.File, name func(manifest.Digest) string) (Captured, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(volume.Fd()), &st); err != nil {
		return Captured{}, fmt.Errorf("%w: statfs of the volume: %w", ErrRefused, err)
	}
	capacity := int64(st.Blocks) * int64(st.Bsize)
	tmp, err := os.MkdirTemp(s.dir, tmpPrefix)
	if err != nil {
		return Captured{}, err
	}
	c, m, err := writeTree(volume, tmp, capacity)
	if err == nil {
		c.Name, c.Manifest = name(m.Digest()), m.Digest()
		err = s.commit(tmp, c.Name, m.Digest())
	}
	if err != nil {
		if rmErr := os.RemoveAll(tmp); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
		return Captured{}, err
	}
	return c, nil
}

// writeTree copies the volume's files into tmp/tree, and writes tmp/manifest. Once the volume passed every check, it
// syncs each file and each directory it wrote once, so a refused capture costs no sync.
func writeTree(volume *os.File, tmp string, capacity int64) (Captured, manifest.Manifest, error) {
	var c Captured
	var files []manifest.File
	dirs := map[string]bool{tmp: true, filepath.Join(tmp, treeDir): true}
	err := walk(volume, func(rel string, src *os.File, fi fs.FileInfo) error {
		if c.Bytes += fi.Size(); c.Bytes > capacity {
			return fmt.Errorf("%w: the files hold more than the volume's %d bytes", ErrRefused, capacity)
		}
		dst := filepath.Join(tmp, treeDir, filepath.FromSlash(rel))
		for d := filepath.Dir(dst); !dirs[d]; d = filepath.Dir(d) {
			dirs[d] = true
		}
		d, err := copyOut(src, dst, fi.Size())
		if err != nil {
			return err
		}
		afterCopy(rel)
		if now, err := src.Stat(); err != nil || now.Size() != fi.Size() || !now.ModTime().Equal(fi.ModTime()) {
			return fmt.Errorf("%w: %s changed while it was copied", ErrRefused, rel)
		}
		f, err := manifest.NewFile(rel, fi.Size(), d)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrRefused, err)
		}
		files = append(files, f)
		if fi.Size() > 0 && !strings.HasSuffix(rel, ".lock") {
			c.NewFiles++
		}
		return nil
	})
	if err != nil {
		return Captured{}, manifest.Manifest{}, err
	}
	if c.NewFiles == 0 {
		return Captured{}, manifest.Manifest{}, fmt.Errorf("%w: no non-empty file other than *.lock under %s", ErrRefused, strings.Join(Subtrees, " or "))
	}
	m, err := manifest.New(files)
	if err != nil {
		return Captured{}, manifest.Manifest{}, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	c.Files = m.Len()
	if err := writeSynced(filepath.Join(tmp, manifestName), encode(m)); err != nil {
		return Captured{}, manifest.Manifest{}, err
	}
	for _, f := range files {
		if err := syncFile(filepath.Join(tmp, treeDir, filepath.FromSlash(f.Path))); err != nil {
			return Captured{}, manifest.Manifest{}, err
		}
	}
	for d := range dirs {
		if err := syncFile(d); err != nil {
			return Captured{}, manifest.Manifest{}, err
		}
	}
	return c, m, nil
}

// copyOut copies size bytes of src into a new file dst, and returns their sha256. A read that ends early or
// goes past size is a change, which refuses the capture. A failed read refuses it too, as the pod's filesystem gave it.
func copyOut(src *os.File, dst string, size int64) (manifest.Digest, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return manifest.Digest{}, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return manifest.Digest{}, err
	}
	defer out.Close()
	h := manifest.SHA256.NewHasher(size)
	in := &sourceReader{r: io.LimitReader(src, size+1)}
	n, err := io.Copy(out, io.TeeReader(in, h))
	switch {
	case in.err != nil:
		return manifest.Digest{}, fmt.Errorf("%w: read %s: %w", ErrRefused, src.Name(), in.err)
	case err != nil:
		return manifest.Digest{}, err
	case n != size:
		return manifest.Digest{}, fmt.Errorf("%w: %s changed while it was copied", ErrRefused, src.Name())
	}
	return h.Digest(), out.Close()
}

// sourceReader keeps the error of the pod's file apart from the node's.
type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

// commit renames tmp to the tree name and writes its marker, under the tree's exclusive lock. A complete tree of that
// name is already this one, since the name holds the digest, so tmp is dropped. One without a marker is replaced.
func (s *Store) commit(tmp, name string, digest manifest.Digest) error {
	if !treeName.MatchString(name) {
		return fmt.Errorf("compile: %q is not a tree name", name)
	}
	unlock := s.locks.lock(name)
	defer unlock()
	dir := filepath.Join(s.dir, name)
	switch _, err := s.read(name); {
	case err == nil:
		return os.RemoveAll(tmp)
	case !errors.Is(err, ErrNotFound):
		return err
	}
	if err := s.trash(dir); err != nil {
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	if err := syncFile(s.dir); err != nil {
		return err
	}
	if err := writeSynced(filepath.Join(dir, markerName), []byte(digest.String())); err != nil {
		return err
	}
	return syncFile(dir)
}

// trash deletes dir, first renaming it to a tmp- dir, so no crash leaves a tree with its marker and missing files.
func (s *Store) trash(dir string) error {
	var b [6]byte
	rand.Read(b[:])
	trash := filepath.Join(s.dir, tmpPrefix+hex.EncodeToString(b[:]))
	switch err := os.Rename(dir, trash); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	if err := syncFile(s.dir); err != nil {
		return err
	}
	return os.RemoveAll(trash)
}

// Prune deletes every tree that keep rejects or that has no marker, and every tmp- dir, and returns the names of the
// trees it deleted. It waits for a copy of a tree to end before it deletes it.
func (s *Store) Prune(keep func(name string) bool) ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var removed []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasPrefix(name, tmpPrefix):
			if err := os.RemoveAll(filepath.Join(s.dir, name)); err != nil {
				return removed, err
			}
		case treeName.MatchString(name):
			_, err := s.read(name)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return removed, err
			}
			if err == nil && keep(name) {
				continue
			}
			unlock := s.locks.lock(name)
			err = s.trash(filepath.Join(s.dir, name))
			unlock()
			if err != nil {
				return removed, err
			}
			removed = append(removed, name)
		}
	}
	return removed, nil
}

// Discard removes the marker of tree name, so no pod gets it again and Prune deletes it.
func (s *Store) Discard(name string) error {
	if !treeName.MatchString(name) {
		return nil
	}
	unlock := s.locks.lock(name)
	defer unlock()
	dir := filepath.Join(s.dir, name)
	if err := os.Remove(filepath.Join(dir, markerName)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncFile(dir)
}

// Copy copies the complete tree name, whose manifest has digest, into the empty directory open as dst: a new volume's
// root, which only the agent has seen. Directories are made writable by every user and files by every user, since the
// engine may not run as root. Nothing is synced: a crash loses a volume that no pod has started on. It holds the tree's
// lock shared, so a removal waits for it. It returns ErrNotFound when no such tree is on disk.
func (s *Store) Copy(name string, digest manifest.Digest, dst *os.File) error {
	if !treeName.MatchString(name) {
		return ErrNotFound
	}
	unlock := s.locks.rlock(name)
	defer unlock()
	m, err := s.read(name)
	if err != nil {
		return err
	}
	if m.Digest() != digest {
		return ErrNotFound
	}
	root := int(dst.Fd())
	made := map[string]bool{".": true}
	for _, f := range m.Files() {
		var parents []string
		for d := path.Dir(f.Path); !made[d]; d = path.Dir(d) {
			parents = append(parents, d)
			made[d] = true
		}
		for i := len(parents) - 1; i >= 0; i-- {
			if err := unix.Mkdirat(root, parents[i], 0o777); err != nil && !errors.Is(err, unix.EEXIST) {
				return fmt.Errorf("make %s: %w", parents[i], err)
			}
			if err := unix.Fchmodat(root, parents[i], 0o777, 0); err != nil {
				return fmt.Errorf("open %s to every user: %w", parents[i], err)
			}
		}
		if err := copyIn(filepath.Join(s.dir, name, treeDir, filepath.FromSlash(f.Path)), root, f); err != nil {
			return err
		}
	}
	return nil
}

func copyIn(src string, root int, f manifest.File) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fd, err := unix.Openat(root, f.Path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o666)
	if err != nil {
		return fmt.Errorf("create %s: %w", f.Path, err)
	}
	out := os.NewFile(uintptr(fd), f.Path)
	defer out.Close()
	if err := out.Chmod(0o666); err != nil {
		return err
	}
	n, err := io.Copy(out, in)
	if err != nil {
		return fmt.Errorf("copy %s: %w", f.Path, err)
	}
	if n != f.Size {
		return fmt.Errorf("tree file %s holds %d bytes, and its manifest says %d", f.Path, n, f.Size)
	}
	return out.Close()
}

// NewFiles counts the non-empty files, other than *.lock, in the captured subtrees of the volume open as volume that
// the complete tree seed does not hold. A pod that started from seed and wrote none hit it. It refuses the volume for
// the reasons walk gives, and returns ErrNotFound when the tree is gone.
func (s *Store) NewFiles(seed string, volume *os.File) (int, error) {
	if !treeName.MatchString(seed) {
		return 0, ErrNotFound
	}
	unlock := s.locks.rlock(seed)
	m, err := s.read(seed)
	unlock()
	if err != nil {
		return 0, err
	}
	held := make(map[string]bool, m.Len())
	for _, f := range m.Files() {
		held[f.Path] = true
	}
	n := 0
	err = walk(volume, func(rel string, _ *os.File, fi fs.FileInfo) error {
		if fi.Size() > 0 && !strings.HasSuffix(rel, ".lock") && !held[rel] {
			n++
		}
		return nil
	})
	return n, err
}

// walk calls visit for every regular file in the captured subtrees of the volume whose root is open as root, with its
// slash-separated path and the file open for reading. It trusts no path: it opens each entry by its own name, relative
// to its open directory, without following a symlink, and checks the type of what it opened. It refuses, with an error
// that wraps ErrRefused, a symlink, a device, a socket, a pipe, a setuid or setgid file, a directory that changed while
// it was walked, a path longer than maxPath, and more than v1alpha1.MaxCompileCacheFiles files or directories.
func walk(root *os.File, visit func(rel string, f *os.File, fi fs.FileInfo) error) error {
	var files, dirs int
	var walkDir func(d *os.File, rel string) error
	walkDir = func(d *os.File, rel string) error {
		before, err := d.Stat()
		if err != nil {
			return fmt.Errorf("%w: stat %s: %w", ErrRefused, rel, err)
		}
		names, err := d.Readdirnames(-1)
		if err != nil {
			return fmt.Errorf("%w: list %s: %w", ErrRefused, rel, err)
		}
		for _, name := range names {
			child := path.Join(rel, name)
			if len(child) > maxPath {
				return fmt.Errorf("%w: a path under %s is longer than %d bytes", ErrRefused, rel, maxPath)
			}
			f, err := openAt(d, name, child, 0)
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: %s changed during the capture", ErrRefused, rel)
			}
			if err != nil {
				return err
			}
			err = func() error {
				fi, err := f.Stat()
				switch {
				case err != nil:
					return fmt.Errorf("%w: stat %s: %w", ErrRefused, child, err)
				case fi.IsDir():
					if dirs++; dirs > v1alpha1.MaxCompileCacheFiles {
						return fmt.Errorf("%w: more than %d directories", ErrRefused, v1alpha1.MaxCompileCacheFiles)
					}
					return walkDir(f, child)
				case !fi.Mode().IsRegular():
					return fmt.Errorf("%w: %s is a %v, not a file or a directory", ErrRefused, child, fi.Mode().Type())
				case fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0:
					return fmt.Errorf("%w: %s is setuid or setgid", ErrRefused, child)
				}
				if files++; files > v1alpha1.MaxCompileCacheFiles {
					return fmt.Errorf("%w: more than %d files", ErrRefused, v1alpha1.MaxCompileCacheFiles)
				}
				return visit(child, f, fi)
			}()
			f.Close()
			if err != nil {
				return err
			}
		}
		if after, err := d.Stat(); err != nil || !after.ModTime().Equal(before.ModTime()) {
			return fmt.Errorf("%w: %s changed during the capture", ErrRefused, rel)
		}
		return nil
	}
	for _, sub := range Subtrees {
		d, err := openDir(root, sub)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = walkDir(d, sub)
		d.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// openDir opens the directory at the slash-separated path sub of root, one component at a time.
func openDir(root *os.File, sub string) (*os.File, error) {
	d := root
	var rel string
	for name := range strings.SplitSeq(sub, "/") {
		rel = path.Join(rel, name)
		next, err := openAt(d, name, rel, unix.O_DIRECTORY)
		if d != root {
			d.Close()
		}
		if err != nil {
			return nil, err
		}
		d = next
	}
	return d, nil
}

// openAt opens the entry name of the directory d, whose path in the volume is rel, without following a symlink and
// without waiting on a pipe. A missing entry gives an error that is fs.ErrNotExist; any other failure refuses.
func openAt(d *os.File, name, rel string, flags int) (*os.File, error) {
	fd, err := unix.Openat(int(d.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|flags, 0)
	switch {
	case err == nil:
		// Blocking again, so os.NewFile does not put a regular file in the netpoller.
		if err := unix.SetNonblock(fd, false); err != nil {
			unix.Close(fd)
			return nil, err
		}
		return os.NewFile(uintptr(fd), rel), nil
	case errors.Is(err, unix.ENOENT):
		return nil, fmt.Errorf("%w: %s", fs.ErrNotExist, rel)
	case errors.Is(err, unix.ELOOP):
		return nil, fmt.Errorf("%w: %s is a symlink", ErrRefused, rel)
	}
	return nil, fmt.Errorf("%w: open %s: %w", ErrRefused, rel, err)
}

func writeSynced(name string, b []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return f.Close()
}

// syncFile syncs the file or directory name.
func syncFile(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// keyedRWMutex is a set of read-write mutexes, one per key, that exist only while held or awaited.
type keyedRWMutex struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	sync.RWMutex
	refs int
}

func (k *keyedRWMutex) acquire(key string) *keyedEntry {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{}
		k.m[key] = e
	}
	e.refs++
	return e
}

func (k *keyedRWMutex) release(key string, e *keyedEntry) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if e.refs--; e.refs == 0 {
		delete(k.m, key)
	}
}

func (k *keyedRWMutex) lock(key string) (unlock func()) {
	e := k.acquire(key)
	e.Lock()
	return func() { e.Unlock(); k.release(key, e) }
}

func (k *keyedRWMutex) rlock(key string) (unlock func()) {
	e := k.acquire(key)
	e.RLock()
	return func() { e.RUnlock(); k.release(key, e) }
}
