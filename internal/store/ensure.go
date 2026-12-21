package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
)

const (
	DefaultWorkers   = 8
	DefaultChunkSize = 64 << 20
	copyBufSize      = 1 << 20
)

type EnsureOptions struct {
	// Workers bounds concurrent source reads. Default DefaultWorkers.
	Workers int
	// ChunkSize is the range fetched per source read for blobs started by this call. A partial blob resumes with the
	// chunk size it was started with. Default DefaultChunkSize.
	ChunkSize int64
	// Progress, if set, is called with bytes present so far and the manifest total. Calls are serialized.
	Progress func(done, total int64)
}

// Ensure makes revisions/<rev> hold exactly the files of m, fetching from src only the bytes not already on disk.
// It is a no-op when the revision is already complete with the same manifest.
func (s *Store) Ensure(ctx context.Context, rev manifest.RevisionName, m manifest.Manifest, src source.Source, opts EnsureOptions) error {
	if rev.IsZero() {
		return errors.New("store: empty revision name")
	}
	if opts.Workers <= 0 {
		opts.Workers = DefaultWorkers
	}
	if opts.ChunkSize <= 0 {
		opts.ChunkSize = DefaultChunkSize
	}
	unlock := s.Lock(rev)
	defer unlock()

	dir := s.revDir(rev)
	want := m.Digest()
	got, err := readMarker(dir)
	if err != nil {
		return err
	}
	if got == want {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// The marker goes first, durably: nothing below may run while a marker claims a tree it is about to change.
	if err := os.Remove(filepath.Join(dir, completeName)); err == nil {
		if err := syncDir(dir); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dirs, err := prune(dir, m)
	if err != nil {
		return err
	}
	if err := s.fetchAll(ctx, dir, m, src, opts); err != nil {
		return err
	}
	// Links must be durable before the marker that vouches for them.
	for _, d := range dirs {
		if err := syncDir(d); err != nil {
			return err
		}
	}
	return writeMarker(dir, want)
}

// prune removes everything under dir that is not a file or directory of m, and returns the directories m needs.
func prune(dir string, m manifest.Manifest) ([]string, error) {
	files := map[string]bool{}
	dirs := map[string]bool{".": true}
	for _, f := range m.Files() {
		files[f.Path] = true
		for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		switch {
		case rel == ".":
			return nil
		case e.IsDir() && dirs[rel]:
			return nil
		case e.IsDir():
			if err := os.RemoveAll(p); err != nil {
				return err
			}
			return fs.SkipDir
		case files[rel]:
			return nil
		}
		return os.Remove(p)
	})
	out := make([]string, 0, len(dirs))
	for d := range dirs {
		out = append(out, filepath.Join(dir, filepath.FromSlash(d)))
	}
	return out, err
}

func writeMarker(dir string, d manifest.Digest) error {
	tmp := filepath.Join(dir, completeName+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(d.String() + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, completeName)); err != nil {
		return err
	}
	return syncDir(dir)
}

type progress struct {
	mu          sync.Mutex
	done, total int64
	fn          func(done, total int64)
}

func (p *progress) add(n int64) {
	if p.fn == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done += n
	p.fn(p.done, p.total)
}

func (s *Store) fetchAll(ctx context.Context, revDir string, m manifest.Manifest, src source.Source, opts EnsureOptions) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	p := &progress{total: m.Size(), fn: opts.Progress}
	reads := make(chan struct{}, opts.Workers)
	files := make(chan manifest.File)
	var wg sync.WaitGroup
	for range min(opts.Workers, m.Len()) {
		wg.Go(func() {
			for f := range files {
				if err := s.ensureFile(ctx, revDir, f, src, reads, opts.ChunkSize, p); err != nil {
					cancel(err)
				}
			}
		})
	}
feed:
	for _, f := range m.Files() {
		select {
		case files <- f:
		case <-ctx.Done():
			break feed
		}
	}
	close(files)
	wg.Wait()
	return context.Cause(ctx)
}

type blobPhase uint8

const (
	blobAbsent blobPhase = iota
	blobPartial
	blobPresent
)

// blobState is what disk says about one blob.
type blobState struct {
	phase blobPhase
	// chunkSize and done describe tmp/<blob> and are set only for blobPartial.
	chunkSize int64
	done      []bool
}

func numChunks(size, chunkSize int64) int { return int((size + chunkSize - 1) / chunkSize) }

func dataName(chunkSize int64) string { return "data-" + strconv.FormatInt(chunkSize, 10) }

func (s *Store) inspectBlob(f manifest.File) (blobState, error) {
	fi, err := os.Lstat(s.blobPath(f.Digest))
	if err == nil {
		if fi.Size() != f.Size {
			return blobState{}, fmt.Errorf("store: %s: blob %s has %d bytes, manifest says %d", f.Path, f.Digest, fi.Size(), f.Size)
		}
		return blobState{phase: blobPresent}, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return blobState{}, err
	}
	dir := s.tmpDir(f.Digest)
	chunkSize, doneIdx, err := readPartial(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && chunkSize == 0 {
		return blobState{phase: blobAbsent}, nil
	}
	if err != nil {
		return blobState{}, err
	}
	if fi, err := os.Lstat(filepath.Join(dir, dataName(chunkSize))); err != nil || fi.Size() != f.Size {
		return blobState{phase: blobAbsent}, nil
	}
	done := make([]bool, numChunks(f.Size, chunkSize))
	for _, i := range doneIdx {
		if i >= 0 && i < len(done) {
			done[i] = true
		}
	}
	return blobState{phase: blobPartial, chunkSize: chunkSize, done: done}, nil
}

// readPartial reads the partial download in dir: the chunk size its data file was started with, and the indexes of
// its finished chunks. chunkSize is 0 when dir does not hold exactly one data file.
func readPartial(dir string) (chunkSize int64, doneIdx []int, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, nil, err
	}
	for _, e := range entries {
		if v, ok := strings.CutPrefix(e.Name(), "data-"); ok {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 || chunkSize != 0 {
				return 0, nil, nil
			}
			chunkSize = n
		} else if v, ok := strings.CutSuffix(e.Name(), ".done"); ok {
			if i, err := strconv.Atoi(v); err == nil {
				doneIdx = append(doneIdx, i)
			}
		}
	}
	return chunkSize, doneIdx, nil
}

// ensureFile makes f's blob present and links it into revDir. It holds the digest lock throughout, so concurrent
// revisions fetch a shared blob once and garbage collection never removes a blob between commit and link.
func (s *Store) ensureFile(ctx context.Context, revDir string, f manifest.File, src source.Source, reads chan struct{}, chunkSize int64, p *progress) error {
	unlock := s.blobs.lock(f.Digest)
	defer unlock()
	st, err := s.inspectBlob(f)
	if err != nil {
		return err
	}
	if st.phase == blobAbsent {
		if st, err = s.startBlob(f, chunkSize); err != nil {
			return err
		}
	}
	if st.phase == blobPartial {
		if err := s.fetchChunks(ctx, f, st, src, reads, p); err != nil {
			return err
		}
		if err := s.commitBlob(f, st); err != nil {
			return err
		}
	} else {
		p.add(f.Size)
	}
	return s.link(f, revDir)
}

// startBlob creates tmp/<blob> with a preallocated data file, unless that would take the free space below the floor.
// Chunk markers may be written only after this returns, so any tmp dir holding a marker also holds a durable,
// full-size data file.
func (s *Store) startBlob(f manifest.File, chunkSize int64) (blobState, error) {
	dir := s.tmpDir(f.Digest)
	if err := os.RemoveAll(dir); err != nil {
		return blobState{}, err
	}
	if err := s.allocate(dir, f, chunkSize); err != nil {
		return blobState{}, err
	}
	if err := syncDir(dir); err != nil {
		return blobState{}, err
	}
	return blobState{phase: blobPartial, chunkSize: chunkSize, done: make([]bool, numChunks(f.Size, chunkSize))}, nil
}

// allocate makes dir and its data file, preallocated and synced, if f's size leaves the free space at or above the
// floor. A refused blob leaves nothing behind.
func (s *Store) allocate(dir string, f manifest.File, chunkSize int64) error {
	s.alloc.Lock()
	defer s.alloc.Unlock()
	u, err := s.Usage()
	if err != nil {
		return err
	}
	if f.Size > 0 && u.Free-f.Size < u.Floor {
		return fmt.Errorf("%w: %s needs %d bytes, and %d are free above the floor of %d", ErrBelowFloor, f.Path, f.Size, max(0, u.Free-u.Floor), u.Floor)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	data, err := os.OpenFile(filepath.Join(dir, dataName(chunkSize)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	err = preallocate(data, f.Size)
	if err == nil {
		err = data.Sync()
	}
	if cerr := data.Close(); err == nil {
		err = cerr
	}
	return err
}

// Unallocated returns the disk space Ensure has still to take for m: the size of each of its blobs that is neither
// in blobs/ nor started in tmp/, once however many files share it. A started blob took its space when it started.
// Like Scan, it takes no locks.
func (s *Store) Unallocated(m manifest.Manifest) (int64, error) {
	var n int64
	seen := map[manifest.Digest]bool{}
	for _, f := range m.Files() {
		if seen[f.Digest] {
			continue
		}
		seen[f.Digest] = true
		// A blob of the wrong size takes no more space: the fetch that finds it fails, and says why.
		if _, err := os.Lstat(s.blobPath(f.Digest)); err == nil {
			continue
		}
		st, err := s.inspectBlob(f)
		if err != nil {
			return 0, err
		}
		if st.phase == blobAbsent {
			n += f.Size
		}
	}
	return n, nil
}

func (s *Store) fetchChunks(ctx context.Context, f manifest.File, st blobState, src source.Source, reads chan struct{}, p *progress) error {
	dir := s.tmpDir(f.Digest)
	data, err := os.OpenFile(filepath.Join(dir, dataName(st.chunkSize)), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer data.Close()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
chunks:
	for i, done := range st.done {
		off := int64(i) * st.chunkSize
		n := min(st.chunkSize, f.Size-off)
		if done {
			p.add(n)
			continue
		}
		select {
		case reads <- struct{}{}:
		case <-ctx.Done():
			break chunks
		}
		if ctx.Err() != nil {
			<-reads
			break
		}
		wg.Go(func() {
			defer func() { <-reads }()
			if err := fetchChunk(ctx, data, dir, f, i, off, n, src); err != nil {
				cancel(err)
				return
			}
			p.add(n)
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

func fetchChunk(ctx context.Context, data *os.File, dir string, f manifest.File, idx int, off, n int64, src source.Source) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r, err := src.Open(ctx, f, off, n)
	if err != nil {
		return fmt.Errorf("store: fetch %s [%d, +%d): %w", f.Path, off, n, err)
	}
	defer r.Close()
	got, err := io.CopyBuffer(io.NewOffsetWriter(data, off), io.LimitReader(r, n), make([]byte, min(n, copyBufSize)))
	if err != nil {
		return fmt.Errorf("store: fetch %s [%d, +%d): %w", f.Path, off, n, err)
	}
	if got != n {
		return fmt.Errorf("store: fetch %s [%d, +%d): source returned %d bytes: %w", f.Path, off, n, got, io.ErrUnexpectedEOF)
	}
	// The marker may only exist once the chunk's bytes are durable, or a crash could leave a marker over zeros.
	if err := data.Sync(); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, strconv.Itoa(idx)+".done"), nil, 0o644)
}

// commitBlob verifies the fetched data in one sequential pass and renames it into blobs/. On a mismatch it deletes
// the partial download so the next Ensure starts over.
func (s *Store) commitBlob(f manifest.File, st blobState) error {
	dir := s.tmpDir(f.Digest)
	data := filepath.Join(dir, dataName(st.chunkSize))
	got, err := hashFile(data, f)
	if err != nil {
		return err
	}
	if got != f.Digest {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s: want %s, got %s", ErrDigestMismatch, f.Path, f.Digest, got)
	}
	dst := s.blobPath(f.Digest)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(data, dst); err != nil {
		return err
	}
	if err := os.Chmod(dst, 0o444); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(dst)); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func hashFile(p string, f manifest.File) (manifest.Digest, error) {
	file, err := os.Open(p)
	if err != nil {
		return manifest.Digest{}, err
	}
	defer file.Close()
	adviseSequential(file)
	h := f.Digest.Alg().NewHasher(f.Size)
	if _, err := io.CopyBuffer(h, file, make([]byte, warmBlockSize)); err != nil {
		return manifest.Digest{}, err
	}
	return h.Digest(), nil
}

// link makes revDir/<f.Path> a hardlink of f's blob, replacing whatever else is there.
func (s *Store) link(f manifest.File, revDir string) error {
	blob := s.blobPath(f.Digest)
	dst := filepath.Join(revDir, filepath.FromSlash(f.Path))
	if fi, err := os.Lstat(dst); err == nil {
		bi, err := os.Lstat(blob)
		if err != nil {
			return err
		}
		if os.SameFile(fi, bi) {
			return nil
		}
		if err := os.Remove(dst); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.Link(blob, dst)
}
