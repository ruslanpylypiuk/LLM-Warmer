package store

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/dir"
)

const testChunk = 64 << 10

func randBytes(seed uint64, n int) []byte {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], seed)
	b := make([]byte, n)
	_, _ = rand.NewChaCha8(key).Read(b)
	return b
}

// writeSource writes files under dir and returns their manifest.
func writeSource(t testing.TB, dir string, files map[string][]byte) manifest.Manifest {
	t.Helper()
	for p, b := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return manifestOf(t, files)
}

// manifestOf gives files under 1 KiB git blob ids, like Hugging Face's non-LFS files, and the rest sha256.
func manifestOf(t testing.TB, files map[string][]byte) manifest.Manifest {
	t.Helper()
	var entries []manifest.File
	for p, b := range files {
		alg := manifest.SHA256
		if len(b) < 1024 {
			alg = manifest.GitSHA1
		}
		h := alg.NewHasher(int64(len(b)))
		h.Write(b)
		f, err := manifest.NewFile(p, int64(len(b)), h.Digest())
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, f)
	}
	m, err := manifest.New(entries)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func rev(t testing.TB, s string) manifest.RevisionName {
	t.Helper()
	r, err := manifest.ParseRevisionName(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func open(t testing.TB, root string) *Store {
	t.Helper()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

type read struct {
	path string
	off  int64
}

// countingSource records every Open and can fail chosen ranges.
type countingSource struct {
	src  source.Source
	fail func(f manifest.File, off int64) error

	mu    sync.Mutex
	reads []read
}

func (c *countingSource) Open(ctx context.Context, f manifest.File, off, n int64) (io.ReadCloser, error) {
	c.mu.Lock()
	c.reads = append(c.reads, read{f.Path, off})
	c.mu.Unlock()
	if c.fail != nil {
		if err := c.fail(f, off); err != nil {
			return nil, err
		}
	}
	return c.src.Open(ctx, f, off, n)
}

func (c *countingSource) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reads)
}

func opts() EnsureOptions { return EnsureOptions{Workers: 4, ChunkSize: testChunk} }

// assertRevision checks that a revision is complete and holds exactly the given files.
func assertRevision(t *testing.T, s *Store, r manifest.RevisionName, files map[string][]byte) {
	t.Helper()
	p, err := s.Path(r)
	if err != nil {
		t.Fatalf("Path(%s): %v", r, err)
	}
	got := map[string]bool{}
	err = filepath.WalkDir(p, func(fp string, e fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if rel, _ := filepath.Rel(p, fp); e.Type().IsRegular() && rel != completeName {
			got[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		b, err := os.ReadFile(filepath.Join(p, filepath.FromSlash(name)))
		if err != nil || !bytes.Equal(b, want) {
			t.Errorf("%s/%s: content differs (err %v)", r, name, err)
		}
		delete(got, name)
	}
	if len(got) > 0 {
		t.Errorf("%s has extra files %v", r, got)
	}
}

func blobCount(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(filepath.Join(root, "blobs"), func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		if e.Type().IsRegular() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

var sample = map[string][]byte{
	"config.json":                      []byte(`{"a":1}`),
	"model-00001-of-00002.safetensors": randBytes(1, 5*testChunk+123),
	"model-00002-of-00002.safetensors": randBytes(2, 3*testChunk),
	"nested/dir/tokenizer.txt":         randBytes(3, 2000),
	"empty":                            {},
}

func TestEnsureTwiceReadsNothingTheSecondTime(t *testing.T) {
	src := t.TempDir()
	m := writeSource(t, src, sample)
	s := open(t, t.TempDir())
	cs := &countingSource{src: dir.New(src)}
	r := rev(t, "r1")
	var last [2]int64
	o := opts()
	o.Progress = func(done, total int64) { last = [2]int64{done, total} }
	if err := s.Ensure(context.Background(), r, m, cs, o); err != nil {
		t.Fatal(err)
	}
	if last != [2]int64{m.Size(), m.Size()} {
		t.Errorf("final progress = %v, want %d of %d", last, m.Size(), m.Size())
	}
	// One read per chunk; the empty file needs none.
	if want := 6 + 3 + 1 + 1; cs.count() != want {
		t.Errorf("first Ensure made %d reads, want %d", cs.count(), want)
	}
	assertRevision(t, s, r, sample)

	cs.reads = nil
	if err := s.Ensure(context.Background(), r, m, cs, opts()); err != nil {
		t.Fatal(err)
	}
	if cs.count() != 0 {
		t.Errorf("second Ensure made %d reads, want 0", cs.count())
	}
}

func TestEnsureRebuildsRevisionFromBlobsWithoutReading(t *testing.T) {
	src := t.TempDir()
	m := writeSource(t, src, sample)
	root := t.TempDir()
	s := open(t, root)
	r := rev(t, "r1")
	if err := s.Ensure(context.Background(), r, m, dir.New(src), opts()); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Path(r)
	// Damage the revision tree: drop the marker and a link, add a stray file.
	for _, name := range []string{completeName, "config.json"} {
		if err := os.Remove(filepath.Join(p, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(p, "nested", "stray"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Path(r); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Path without marker: err = %v, want ErrNotReady", err)
	}
	cs := &countingSource{src: dir.New(src)}
	if err := s.Ensure(context.Background(), r, m, cs, opts()); err != nil {
		t.Fatal(err)
	}
	if cs.count() != 0 {
		t.Errorf("relink made %d reads, want 0", cs.count())
	}
	assertRevision(t, s, r, sample)
}

func TestEnsureResumeReadsOnlyMissingChunks(t *testing.T) {
	src := t.TempDir()
	big := randBytes(4, 8*testChunk)
	m := writeSource(t, src, map[string][]byte{"big": big})
	s := open(t, t.TempDir())
	r := rev(t, "r1")
	boom := errors.New("connection reset")
	failing := &countingSource{src: dir.New(src), fail: func(_ manifest.File, off int64) error {
		if off == 5*testChunk {
			return boom
		}
		return nil
	}}
	o := opts()
	o.Workers = 1
	if err := s.Ensure(context.Background(), r, m, failing, o); !errors.Is(err, boom) {
		t.Fatalf("Ensure with failing source: err = %v, want %v", err, boom)
	}
	if _, err := s.Path(r); !errors.Is(err, ErrNotReady) {
		t.Fatalf("Path after failed Ensure: err = %v, want ErrNotReady", err)
	}

	cs := &countingSource{src: dir.New(src)}
	if err := s.Ensure(context.Background(), r, m, cs, opts()); err != nil {
		t.Fatal(err)
	}
	var offs []int64
	for _, rd := range cs.reads {
		offs = append(offs, rd.off)
	}
	slices.Sort(offs)
	if want := []int64{5 * testChunk, 6 * testChunk, 7 * testChunk}; !slices.Equal(offs, want) {
		t.Errorf("resume read offsets %v, want %v", offs, want)
	}
	assertRevision(t, s, r, map[string][]byte{"big": big})
}

func TestEnsureRejectsCorruptSource(t *testing.T) {
	src := t.TempDir()
	good := randBytes(5, 3*testChunk)
	m := writeSource(t, src, map[string][]byte{"weights.bin": good})
	bad := slices.Clone(good)
	bad[2*testChunk+7] ^= 0x01
	if err := os.WriteFile(filepath.Join(src, "weights.bin"), bad, 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	s := open(t, root)
	r := rev(t, "r1")
	err := s.Ensure(context.Background(), r, m, dir.New(src), opts())
	if !errors.Is(err, ErrDigestMismatch) || !strings.Contains(err.Error(), "weights.bin") {
		t.Fatalf("err = %v, want ErrDigestMismatch naming weights.bin", err)
	}
	if n := blobCount(t, root); n != 0 {
		t.Errorf("%d blobs after failed verification, want 0", n)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 0 {
		t.Errorf("tmp holds %d entries after failed verification, want 0", len(entries))
	}
	if _, err := s.Path(r); !errors.Is(err, ErrNotReady) {
		t.Errorf("Path: err = %v, want ErrNotReady", err)
	}
}

func TestRemoveKeepsBlobsOtherRevisionsLink(t *testing.T) {
	src := t.TempDir()
	shared := randBytes(6, 2*testChunk)
	filesA := map[string][]byte{"a.bin": randBytes(7, testChunk), "shared.bin": shared}
	filesB := map[string][]byte{"b.bin": randBytes(8, testChunk), "sub/shared-copy.bin": shared}
	mA := writeSource(t, src, filesA)
	mB := writeSource(t, src, filesB)
	root := t.TempDir()
	s := open(t, root)
	a, b := rev(t, "a"), rev(t, "b")
	for _, x := range []struct {
		r manifest.RevisionName
		m manifest.Manifest
	}{{a, mA}, {b, mB}} {
		if err := s.Ensure(context.Background(), x.r, x.m, dir.New(src), opts()); err != nil {
			t.Fatal(err)
		}
	}
	if n := blobCount(t, root); n != 3 {
		t.Fatalf("%d blobs, want 3", n)
	}
	if err := s.Remove(a, nil); err != nil {
		t.Fatal(err)
	}
	if n := blobCount(t, root); n != 2 {
		t.Errorf("after Remove(a): %d blobs, want 2", n)
	}
	assertRevision(t, s, b, filesB)
	if _, err := s.Path(a); !errors.Is(err, ErrNotReady) {
		t.Errorf("Path(a) after Remove: err = %v, want ErrNotReady", err)
	}
	if err := s.Remove(b, nil); err != nil {
		t.Fatal(err)
	}
	if n := blobCount(t, root); n != 0 {
		t.Errorf("after Remove(b): %d blobs, want 0", n)
	}
	if err := s.Remove(b, nil); err != nil {
		t.Errorf("Remove of absent revision: %v", err)
	}
	if revs, _ := s.Scan(); len(revs) != 0 {
		t.Errorf("Scan after removing all = %v", revs)
	}
}

func TestRemoveGuardRefusalKeepsRevision(t *testing.T) {
	src := t.TempDir()
	files := map[string][]byte{"a.bin": randBytes(9, testChunk)}
	m := writeSource(t, src, files)
	s := open(t, t.TempDir())
	r := rev(t, "a")
	if err := s.Ensure(context.Background(), r, m, dir.New(src), opts()); err != nil {
		t.Fatal(err)
	}
	busy := errors.New("mounted")
	if err := s.Remove(r, func() error { return busy }); !errors.Is(err, busy) {
		t.Fatalf("Remove with a refusing guard: err = %v, want %v", err, busy)
	}
	assertRevision(t, s, r, files)
	if err := s.Remove(r, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Path(r); !errors.Is(err, ErrNotReady) {
		t.Errorf("Path after Remove: err = %v, want ErrNotReady", err)
	}
}

func TestConcurrentEnsureFetchesSharedBlobOnce(t *testing.T) {
	src := t.TempDir()
	shared := randBytes(9, 6*testChunk)
	m1 := writeSource(t, src, map[string][]byte{"w.bin": shared})
	m2 := writeSource(t, src, map[string][]byte{"w.bin": shared, "extra": []byte("x")})
	s := open(t, t.TempDir())
	cs := &countingSource{src: dir.New(src)}
	var wg sync.WaitGroup
	for i, m := range []manifest.Manifest{m1, m2} {
		wg.Go(func() {
			if err := s.Ensure(context.Background(), rev(t, []string{"r1", "r2"}[i]), m, cs, opts()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if want := 6 + 1; cs.count() != want {
		t.Errorf("%d reads, want %d (shared blob fetched once)", cs.count(), want)
	}
}

func TestPathOfIncompleteRevision(t *testing.T) {
	s := open(t, t.TempDir())
	if _, err := s.Path(rev(t, "missing")); !errors.Is(err, ErrNotReady) {
		t.Errorf("Path(missing): err = %v, want ErrNotReady", err)
	}
	if _, _, err := s.Resident(rev(t, "missing")); !errors.Is(err, ErrNotReady) {
		t.Errorf("Resident(missing): err = %v, want ErrNotReady", err)
	}
}

func TestScanAfterReopen(t *testing.T) {
	src := t.TempDir()
	m := writeSource(t, src, sample)
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	done, partial := rev(t, "done"), rev(t, "partial")
	if err := s.Ensure(context.Background(), done, m, dir.New(src), opts()); err != nil {
		t.Fatal(err)
	}
	mPartial := writeSource(t, src, map[string][]byte{"p1": randBytes(10, 1500), "p2": randBytes(11, 4*testChunk)})
	failing := &countingSource{src: dir.New(src), fail: func(f manifest.File, _ int64) error {
		if f.Path == "p2" {
			return source.ErrNotFound
		}
		return nil
	}}
	o := opts()
	o.Workers = 1
	if err := s.Ensure(context.Background(), partial, mPartial, failing, o); !errors.Is(err, source.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	before, err := s.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 || time.Since(before[0].VerifiedAt) > time.Minute || !before[1].VerifiedAt.IsZero() {
		t.Fatalf("Scan = %+v, want a fresh VerifiedAt on the complete revision only", before)
	}
	want := []Revision{{Name: done, Manifest: m.Digest(), Bytes: m.Size(), VerifiedAt: before[0].VerifiedAt}, {Name: partial, Bytes: 1500}}
	if !slices.Equal(before, want) {
		t.Errorf("Scan = %+v, want %+v", before, want)
	}
	if !before[0].Complete() || before[1].Complete() {
		t.Errorf("Complete() = %v, %v; want true, false", before[0].Complete(), before[1].Complete())
	}
	s.Close()
	s = open(t, root)
	after, err := s.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(after, before) {
		t.Errorf("Scan after reopen = %+v, want %+v", after, before)
	}
}

func TestSecondOpenFailsWhileLocked(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Open: err = %v, want ErrLocked", err)
	}
	s.Close()
	s2, err := Open(root)
	if err != nil {
		t.Fatalf("Open after Close: %v", err)
	}
	s2.Close()
}

func TestResidentAfterWarm(t *testing.T) {
	src := t.TempDir()
	files := map[string][]byte{"w.bin": randBytes(12, 3*testChunk+100), "c.json": []byte("{}")}
	m := writeSource(t, src, files)
	s := open(t, t.TempDir())
	r := rev(t, "r1")
	if err := s.Ensure(context.Background(), r, m, dir.New(src), opts()); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Path(r)
	n, err := Warm(context.Background(), p, 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := m.Size() + int64(len(m.Digest().String())+1); n != want {
		t.Errorf("Warm read %d bytes, want %d (files plus marker)", n, want)
	}
	resident, total, err := s.Resident(r)
	if err != nil {
		t.Fatal(err)
	}
	if total != m.Size() || resident != total {
		t.Errorf("Resident = %d of %d, want %d of %d", resident, total, m.Size(), m.Size())
	}
}

func TestDropPartialsKeepsWantedDownloads(t *testing.T) {
	src := t.TempDir()
	keepData, dropData := randBytes(20, 4*testChunk), randBytes(21, 4*testChunk)
	writeSource(t, src, map[string][]byte{"keep": keepData, "drop": dropData})
	mKeep := manifestOf(t, map[string][]byte{"keep": keepData})
	mDrop := manifestOf(t, map[string][]byte{"drop": dropData})
	root := t.TempDir()
	s := open(t, root)
	// Each revision gets its first two chunks before the third read fails, leaving two partial downloads.
	boom := errors.New("connection reset")
	o := opts()
	o.Workers = 1
	for _, tc := range []struct {
		name string
		m    manifest.Manifest
	}{{"r1", mKeep}, {"r2", mDrop}} {
		failing := &countingSource{src: dir.New(src), fail: func(_ manifest.File, off int64) error {
			if off >= 2*testChunk {
				return boom
			}
			return nil
		}}
		if err := s.Ensure(context.Background(), rev(t, tc.name), tc.m, failing, o); !errors.Is(err, boom) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, boom)
		}
	}
	keep := mKeep.Files()[0].Digest
	if entries, _ := os.ReadDir(filepath.Join(root, "tmp")); len(entries) != 2 {
		t.Fatalf("tmp holds %v, want two partial downloads", entries)
	}

	n, err := s.DropPartials(func(d manifest.Digest) bool { return d == keep })
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "tmp"))
	if n != 1 || len(entries) != 1 || entries[0].Name() != filepath.Base(s.tmpDir(keep)) {
		t.Fatalf("DropPartials dropped %d, tmp holds %v; want 1 dropped and only the kept blob left", n, entries)
	}

	cs := &countingSource{src: dir.New(src)}
	if err := s.Ensure(context.Background(), rev(t, "r1"), mKeep, cs, opts()); err != nil {
		t.Fatal(err)
	}
	if got := cs.count(); got != 2 {
		t.Errorf("resuming the kept blob made %d reads, want 2 (chunks 2 and 3)", got)
	}
	assertRevision(t, s, rev(t, "r1"), map[string][]byte{"keep": keepData})
}

func TestReservedIsWhatPartialDownloadsHoldBeyondTheirFinishedChunks(t *testing.T) {
	src := t.TempDir()
	data := randBytes(22, 4*testChunk)
	m := writeSource(t, src, map[string][]byte{"w.bin": data})
	s := open(t, t.TempDir())
	failing := &countingSource{src: dir.New(src), fail: func(_ manifest.File, off int64) error {
		if off >= 2*testChunk {
			return errors.New("connection reset")
		}
		return nil
	}}
	o := opts()
	o.Workers = 1
	if err := s.Ensure(context.Background(), rev(t, "r1"), m, failing, o); err == nil {
		t.Fatal("Ensure succeeded, want the third read to fail")
	}
	// Allocate the two unfinished chunks, as fallocate does on Linux, also where preallocation leaves a sparse file.
	f, err := os.OpenFile(filepath.Join(s.tmpDir(m.Files()[0].Digest), dataName(testChunk)), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt(randBytes(23, 2*testChunk), 2*testChunk)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Reserved(); err != nil || got != 2*testChunk {
		t.Errorf("Reserved = %d, %v; want %d, the two chunks not fetched yet", got, err, 2*testChunk)
	}

	if err := s.Ensure(context.Background(), rev(t, "r1"), m, dir.New(src), opts()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Reserved(); err != nil || got != 0 {
		t.Errorf("Reserved = %d, %v once the blob is complete; want 0", got, err)
	}
}

func TestUsage(t *testing.T) {
	s := open(t, t.TempDir())
	u, err := s.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if u.Capacity <= 0 || u.Free <= 0 || u.Free > u.Capacity || u.Floor != 0 {
		t.Errorf("Usage = %+v; want 0 < free <= capacity, and no floor", u)
	}
}

// fakeDisk is a filesystem's size and free space as a test sets them. The store's own writes do not change them.
type fakeDisk struct {
	mu             sync.Mutex
	capacity, free int64
}

func (d *fakeDisk) statfs() (int64, int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.capacity, d.free, nil
}

func (d *fakeDisk) setFree(n int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.free = n
}

func openOn(t *testing.T, root string, d *fakeDisk, floorPercent int) *Store {
	t.Helper()
	s, err := OpenWith(root, Options{FloorPercent: floorPercent, Statfs: d.statfs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestUsageHasTheFloor(t *testing.T) {
	s := openOn(t, t.TempDir(), &fakeDisk{capacity: 1000, free: 600}, 15)
	if u, err := s.Usage(); err != nil || u != (Usage{Capacity: 1000, Free: 600, Floor: 150}) {
		t.Errorf("Usage = %+v, %v; want 1000 capacity, 600 free, and a floor of 150", u, err)
	}
}

func TestOpenRefusesAFloorOutsidePercent(t *testing.T) {
	for _, pct := range []int{-1, 101} {
		if _, err := OpenWith(t.TempDir(), Options{FloorPercent: pct}); err == nil {
			t.Errorf("OpenWith a floor of %d percent succeeded", pct)
		}
	}
}

func TestOpenRefusesTmpOnAnotherFilesystem(t *testing.T) {
	root := t.TempDir()
	other, err := os.MkdirTemp("/dev/shm", "modelwarm-test-")
	if err != nil {
		t.Skipf("no second filesystem to test with: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	if err := os.Symlink(other, filepath.Join(root, "tmp")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); !errors.Is(err, ErrCrossDevice) {
		t.Fatalf("Open with tmp on another filesystem: err = %v, want ErrCrossDevice", err)
	}
}

// A fetch starts no file that would take the free space below the floor, so one that something else crowds out stops
// before its next file and takes no more disk. Once the space is back, it resumes where it stopped.
func TestEnsureStopsAtTheFloorAndResumes(t *testing.T) {
	src := t.TempDir()
	files := map[string][]byte{"a.bin": randBytes(1, 3*testChunk), "b.bin": randBytes(2, 3*testChunk), "c.bin": randBytes(3, testChunk)}
	m := writeSource(t, src, files)
	// A floor of 150 chunks, which each file clears with 600 free and none with 150.
	disk := &fakeDisk{capacity: 1000 * testChunk, free: 600 * testChunk}
	s := openOn(t, t.TempDir(), disk, 15)
	crowd := &countingSource{src: dir.New(src), fail: func(f manifest.File, off int64) error {
		if f.Path == "a.bin" && off == 0 {
			disk.setFree(150 * testChunk)
		}
		return nil
	}}
	o := opts()
	o.Workers = 1
	if err := s.Ensure(context.Background(), rev(t, "r1"), m, crowd, o); !errors.Is(err, ErrBelowFloor) {
		t.Fatalf("Ensure = %v, want ErrBelowFloor", err)
	}
	for _, f := range m.Files() {
		_, inBlobs := os.Lstat(s.blobPath(f.Digest))
		_, inTmp := os.Lstat(s.tmpDir(f.Digest))
		if started := inBlobs == nil || inTmp == nil; started != (f.Path == "a.bin") {
			t.Errorf("%s started = %v; want only a.bin, the file before the disk filled", f.Path, started)
		}
	}

	disk.setFree(600 * testChunk)
	cs := &countingSource{src: dir.New(src)}
	if err := s.Ensure(context.Background(), rev(t, "r1"), m, cs, o); err != nil {
		t.Fatal(err)
	}
	assertRevision(t, s, rev(t, "r1"), files)
	for _, r := range cs.reads {
		if r.path == "a.bin" {
			t.Errorf("resumed fetch read a.bin at %d, which the first fetch finished", r.off)
		}
	}
}

// heldSource answers no read until the fetch is cancelled.
type heldSource struct{}

func (heldSource) Open(ctx context.Context, _ manifest.File, _, _ int64) (io.ReadCloser, error) {
	<-ctx.Done()
	return nil, context.Cause(ctx)
}

// Files that start together see each other's space: with room above the floor for one of two, one starts.
func TestFilesStartedTogetherStayAboveTheFloor(t *testing.T) {
	files := map[string][]byte{"a.bin": randBytes(4, 2*testChunk), "b.bin": randBytes(5, 2*testChunk)}
	m := manifestOf(t, files)
	root := t.TempDir()
	// A floor of 15 chunks and 18 free, less what the store preallocates, as on a real disk.
	free := func() int64 {
		n, err := treeBytes(filepath.Join(root, "tmp"))
		if err != nil {
			t.Error(err)
		}
		return 18*testChunk - n
	}
	s, err := OpenWith(root, Options{FloorPercent: 15, Statfs: func() (int64, int64, error) { return 100 * testChunk, free(), nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	o := opts()
	o.Workers = 2
	// Without a refusal nothing ends the fetch but the deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := s.Ensure(ctx, rev(t, "r1"), m, heldSource{}, o); !errors.Is(err, ErrBelowFloor) {
		t.Fatalf("Ensure = %v, want ErrBelowFloor", err)
	}
	if got := free(); got != 16*testChunk {
		t.Errorf("free = %d chunks, want 16: one file started and the other refused", got/testChunk)
	}
}

func TestUnallocatedCountsBlobsNotStarted(t *testing.T) {
	src := t.TempDir()
	shared := randBytes(6, 2*testChunk)
	files := map[string][]byte{"a.bin": randBytes(7, 3*testChunk), "b.bin": shared, "copy/b.bin": shared, "c.bin": randBytes(8, testChunk)}
	m := writeSource(t, src, files)
	s := open(t, t.TempDir())
	if n, err := s.Unallocated(m); err != nil || n != 6*testChunk {
		t.Errorf("Unallocated of a new revision = %d, %v; want %d, each blob once", n, err, 6*testChunk)
	}
	// A revision of a.bin alone fails after its first chunk, which leaves a.bin started.
	failing := &countingSource{src: dir.New(src), fail: func(_ manifest.File, off int64) error {
		if off > 0 {
			return errors.New("injected")
		}
		return nil
	}}
	onlyA := manifestOf(t, map[string][]byte{"a.bin": files["a.bin"]})
	if err := s.Ensure(context.Background(), rev(t, "r0"), onlyA, failing, opts()); err == nil {
		t.Fatal("Ensure succeeded, want the second chunk to fail")
	}
	if n, err := s.Unallocated(m); err != nil || n != 3*testChunk {
		t.Errorf("Unallocated with a.bin started = %d, %v; want %d, b.bin and c.bin", n, err, 3*testChunk)
	}
	if err := s.Ensure(context.Background(), rev(t, "r1"), m, dir.New(src), opts()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Unallocated(m); err != nil || n != 0 {
		t.Errorf("Unallocated of a complete revision = %d, %v; want 0", n, err)
	}
}
