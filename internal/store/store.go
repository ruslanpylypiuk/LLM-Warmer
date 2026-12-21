// Package store is the content-addressed node store. Disk is the only source of truth:
//
//	blobs/<alg>/<hex[0:2]>/<hex>   immutable, verified content
//	revisions/<rev>/<path>         hardlinks into blobs/
//	revisions/<rev>/.complete      manifest digest, written last; its presence means the revision is ready
//	tmp/<alg>-<hex>/data-<chunk>   a blob being fetched, preallocated, chunks written in place
//	tmp/<alg>-<hex>/<idx>.done     a chunk whose bytes are durable in the data file
//	.lock                          flock held by the one Store that owns the root
//
// Every operation derives its work from what is on disk, so it converges when run again after a crash at any point.
//
// A blob takes its disk space whole when its download starts, since its data file is preallocated. That start is where
// the store keeps its floor: it starts no blob whose size would take the filesystem's free space below it.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

var (
	ErrLocked         = errors.New("store: root is owned by another Store")
	ErrNotReady       = errors.New("store: revision is not complete")
	ErrDigestMismatch = errors.New("store: digest mismatch")
	ErrCrossDevice    = errors.New("store: blobs, revisions and tmp must be on one filesystem")
	ErrBelowFloor     = errors.New("store: below the disk floor")
)

// DefaultFloorPercent is the agent's floor: the kubelet's default imagefs.available eviction threshold, which a store
// on the node's root disk shares, so the store never itself pushes that disk into DiskPressure.
const DefaultFloorPercent = 15

const completeName = manifest.ReservedPrefix

type Store struct {
	root  string
	lockf *os.File
	opts  Options
	revs  keyedMutex[manifest.RevisionName]
	blobs keyedMutex[manifest.Digest]
	// alloc is held from the floor check to the preallocation it allows, so two blobs that each fit alone never start
	// together past the floor.
	alloc sync.Mutex
}

type Options struct {
	// FloorPercent is the share of the filesystem, 0 to 100, that the store keeps free. It starts no blob whose size
	// would take the free space below it. 0 lets blobs take every free byte.
	FloorPercent int
	// Statfs, if set, reads the filesystem's size and free space in place of statfs(2), as a test's fake disk does.
	Statfs func() (capacity, free int64, err error)
}

// Open is OpenWith and no floor.
func Open(root string) (*Store, error) { return OpenWith(root, Options{}) }

// OpenWith takes ownership of root, creating it if needed, and clears what a crashed owner left behind: trash, temp
// dirs of blobs that are already committed, and blobs no revision links. Partial downloads stay for Ensure to resume.
// It refuses a root whose subdirectories span filesystems, since commits rename tmp/ into blobs/ and revisions
// hardlink blobs/.
func OpenWith(root string, opts Options) (*Store, error) {
	if opts.FloorPercent < 0 || opts.FloorPercent > 100 {
		return nil, fmt.Errorf("store: floor of %d percent, want 0 to 100", opts.FloorPercent)
	}
	var dev uint64
	for i, d := range []string{"blobs", "revisions", "tmp"} {
		p := filepath.Join(root, d)
		if err := os.MkdirAll(p, 0o755); err != nil {
			return nil, err
		}
		fi, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if dirDev := uint64(fi.Sys().(*syscall.Stat_t).Dev); i == 0 {
			dev = dirDev
		} else if dirDev != dev {
			return nil, fmt.Errorf("%w: %s is on another device than %s", ErrCrossDevice, p, filepath.Join(root, "blobs"))
		}
	}
	f, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, root)
		}
		return nil, fmt.Errorf("store: lock %s: %w", root, err)
	}
	s := &Store{root: root, lockf: f, opts: opts}
	if err := s.sweepTmp(); err != nil {
		f.Close()
		return nil, err
	}
	if err := s.collectGarbage(); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

// Close releases ownership of the root. The Store must not be used afterwards.
func (s *Store) Close() error { return s.lockf.Close() }

// Lock serializes work on one revision within this Store. Ensure and Remove take it, so callers must not hold it
// while calling them.
func (s *Store) Lock(rev manifest.RevisionName) (unlock func()) { return s.revs.lock(rev) }

// LockContext is Lock that gives up when ctx ends. A fetch holds the lock until it is done.
func (s *Store) LockContext(ctx context.Context, rev manifest.RevisionName) (unlock func(), err error) {
	return s.revs.lockContext(ctx, rev)
}

func (s *Store) revDir(rev manifest.RevisionName) string {
	return filepath.Join(s.root, "revisions", rev.String())
}

func (s *Store) blobPath(d manifest.Digest) string {
	return filepath.Join(s.root, "blobs", d.Alg().String(), d.Hex()[:2], d.Hex())
}

func (s *Store) tmpDir(d manifest.Digest) string {
	return filepath.Join(s.root, "tmp", d.Alg().String()+"-"+d.Hex())
}

// Path returns the directory of a complete revision.
func (s *Store) Path(rev manifest.RevisionName) (string, error) {
	dir := s.revDir(rev)
	d, err := readMarker(dir)
	if err != nil {
		return "", err
	}
	if d.IsZero() {
		return "", fmt.Errorf("%w: %s", ErrNotReady, rev)
	}
	return dir, nil
}

// Revision is one revision directory as found on disk.
type Revision struct {
	Name manifest.RevisionName
	// Manifest is the digest recorded by the completion marker, or zero while the revision is incomplete.
	Manifest manifest.Digest
	// Bytes is the total size of the revision's files present on disk.
	Bytes int64
	// VerifiedAt is when the completion marker was written, after every file was verified. Zero while incomplete.
	VerifiedAt time.Time
}

func (r Revision) Complete() bool { return !r.Manifest.IsZero() }

// Scan lists the revisions on disk, sorted by name. Entries that are not valid revision names are ignored. Scan takes
// no locks, so it can report a revision while Ensure fills it.
func (s *Store) Scan() ([]Revision, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "revisions"))
	if err != nil {
		return nil, err
	}
	var out []Revision
	for _, e := range entries {
		name, err := manifest.ParseRevisionName(e.Name())
		if err != nil || !e.IsDir() {
			continue
		}
		dir := s.revDir(name)
		d, err := readMarker(dir)
		if err != nil {
			return nil, err
		}
		n, err := treeBytes(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		r := Revision{Name: name, Manifest: d, Bytes: n}
		if !d.IsZero() {
			fi, err := os.Stat(filepath.Join(dir, completeName))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			r.VerifiedAt = fi.ModTime()
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Revision) int { return strings.Compare(a.Name.String(), b.Name.String()) })
	return out, nil
}

// treeBytes sums the file sizes under dir, skipping entries that vanish during the walk.
func treeBytes(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if p != dir && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !e.Type().IsRegular() || filepath.Dir(p) == dir && strings.HasPrefix(e.Name(), completeName) {
			return nil
		}
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		n += fi.Size()
		return nil
	})
	return n, err
}

// Remove deletes a revision and every blob no other revision links. Removing an absent revision is not an error.
// guard, if not nil, runs under the revision's lock before anything is deleted, and an error from it aborts the
// removal and is returned. A caller that hands the revision out under the same lock passes a guard that refuses while
// it is handed out.
func (s *Store) Remove(rev manifest.RevisionName, guard func() error) error {
	if rev.IsZero() {
		return errors.New("store: empty revision name")
	}
	unlock := s.Lock(rev)
	defer unlock()
	if guard != nil {
		if err := guard(); err != nil {
			return err
		}
	}
	trash := filepath.Join(s.root, "tmp", "trash-"+rev.String()+"-"+randomSuffix())
	switch err := os.Rename(s.revDir(rev), trash); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		// The revision must be gone from revisions/ before its links are dropped; otherwise a crash could leave a
		// complete marker over a half-deleted tree.
		if err := syncDir(filepath.Join(s.root, "revisions")); err != nil {
			return err
		}
		if err := os.RemoveAll(trash); err != nil {
			return err
		}
	}
	return s.collectGarbage()
}

// collectGarbage deletes blobs that no revision links. A blob is only deleted under its digest lock, which Ensure
// holds from finding or fetching a blob until its link exists, so an in-flight Ensure never loses its blob.
func (s *Store) collectGarbage() error {
	blobs := filepath.Join(s.root, "blobs")
	return filepath.WalkDir(blobs, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(blobs, p)
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != 3 {
			return nil
		}
		d, err := manifest.ParseDigest(parts[0] + ":" + parts[2])
		if err != nil || parts[1] != d.Hex()[:2] {
			return nil
		}
		unlock := s.blobs.lock(d)
		defer unlock()
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if linkCount(fi) > 1 {
			return nil
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

func linkCount(fi fs.FileInfo) uint64 {
	return uint64(fi.Sys().(*syscall.Stat_t).Nlink)
}

// DropPartials deletes the partial downloads of blobs that keep rejects, and returns how many it deleted. Callers keep
// every blob of the revisions they still want, so those resume. Each deletion holds the blob's digest lock, so it
// waits for an Ensure that is fetching that blob rather than deleting under it.
func (s *Store) DropPartials(keep func(manifest.Digest) bool) (int, error) {
	tmp := filepath.Join(s.root, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return 0, err
	}
	dropped := 0
	for _, e := range entries {
		algStr, hexStr, ok := strings.Cut(e.Name(), "-")
		if !ok || !e.IsDir() {
			continue
		}
		d, err := manifest.ParseDigest(algStr + ":" + hexStr)
		if err != nil || keep(d) {
			continue
		}
		gone, err := s.dropPartial(d)
		if err != nil {
			return dropped, err
		}
		if gone {
			dropped++
		}
	}
	return dropped, nil
}

func (s *Store) dropPartial(d manifest.Digest) (bool, error) {
	unlock := s.blobs.lock(d)
	defer unlock()
	dir := s.tmpDir(d)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return true, os.RemoveAll(dir)
}

// Usage is the store's filesystem: its size, its free space for an unprivileged writer, and the floor, the free space
// below which the store starts no blob.
type Usage struct{ Capacity, Free, Floor int64 }

func (s *Store) Usage() (Usage, error) {
	var capacity, free int64
	if s.opts.Statfs != nil {
		var err error
		if capacity, free, err = s.opts.Statfs(); err != nil {
			return Usage{}, err
		}
	} else {
		var st unix.Statfs_t
		if err := unix.Statfs(s.root, &st); err != nil {
			return Usage{}, err
		}
		capacity, free = int64(st.Blocks)*int64(st.Bsize), int64(st.Bavail)*int64(st.Bsize)
	}
	return Usage{Capacity: capacity, Free: free, Floor: capacity * int64(s.opts.FloorPercent) / 100}, nil
}

// Reserved returns the space partial downloads hold beyond their finished chunks: preallocated for chunks still to
// fetch, or written by a fetch that has not finished them yet. Usage's free space already excludes it.
func (s *Store) Reserved() (int64, error) {
	tmp := filepath.Join(s.root, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// A fetch may commit or drop a partial download while this reads it.
		dir := filepath.Join(tmp, e.Name())
		chunkSize, doneIdx, err := readPartial(dir)
		if errors.Is(err, fs.ErrNotExist) || err == nil && chunkSize == 0 {
			continue
		}
		if err != nil {
			return 0, err
		}
		fi, err := os.Lstat(filepath.Join(dir, dataName(chunkSize)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		held := fi.Sys().(*syscall.Stat_t).Blocks * 512
		for _, i := range doneIdx {
			if off := int64(i) * chunkSize; i >= 0 && off < fi.Size() {
				held -= min(chunkSize, fi.Size()-off)
			}
		}
		n += max(0, held)
	}
	return n, nil
}

// sweepTmp removes everything in tmp/ except partial downloads of blobs that are not yet committed.
func (s *Store) sweepTmp() error {
	tmp := filepath.Join(s.root, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if algStr, hexStr, ok := strings.Cut(e.Name(), "-"); ok && e.IsDir() {
			if d, err := manifest.ParseDigest(algStr + ":" + hexStr); err == nil {
				if _, err := os.Lstat(s.blobPath(d)); errors.Is(err, fs.ErrNotExist) {
					continue
				}
			}
		}
		if err := os.RemoveAll(filepath.Join(tmp, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func randomSuffix() string {
	var b [6]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// readMarker returns the manifest digest in dir/.complete, or the zero Digest if the marker is missing or unreadable.
func readMarker(dir string) (manifest.Digest, error) {
	b, err := os.ReadFile(filepath.Join(dir, completeName))
	if errors.Is(err, fs.ErrNotExist) {
		return manifest.Digest{}, nil
	}
	if err != nil {
		return manifest.Digest{}, err
	}
	d, err := manifest.ParseDigest(strings.TrimSpace(string(b)))
	if err != nil {
		return manifest.Digest{}, nil
	}
	return d, nil
}
