package store

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const warmBlockSize = 4 << 20

// Resident reports how many bytes of a complete revision's files are in the page cache, page-accurate, and the total.
func (s *Store) Resident(rev manifest.RevisionName) (resident, total int64, err error) {
	dir, err := s.Path(rev)
	if err != nil {
		return 0, 0, err
	}
	err = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() || p == filepath.Join(dir, completeName) {
			return err
		}
		r, t, err := fileResident(p)
		resident += r
		total += t
		return err
	})
	return resident, total, err
}

func fileResident(p string) (resident, size int64, err error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return 0, 0, err
	}
	size = fi.Size()
	mem, err := unix.Mmap(int(f.Fd()), 0, int(size), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return 0, 0, err
	}
	defer unix.Munmap(mem)
	page := int64(unix.Getpagesize())
	vec := make([]byte, (size+page-1)/page)
	// x/sys/unix has no mincore wrapper; the raw call has the same signature on Linux and darwin.
	if _, _, errno := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&mem[0])), uintptr(len(mem)), uintptr(unsafe.Pointer(&vec[0]))); errno != 0 {
		return 0, 0, errno
	}
	for i, v := range vec {
		if v&1 != 0 {
			resident += min(page, size-int64(i)*page)
		}
	}
	return resident, size, nil
}

// Warm reads every regular file under dir into the page cache, workers files at a time, and returns the bytes read.
// Linux charges page cache to the cgroup of the first reader, so callers run it in a process whose cgroup has no
// memory limit; the pages stay cached after that process exits.
func Warm(ctx context.Context, dir string, workers int) (int64, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			paths = append(paths, p)
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var total atomic.Int64
	queue := make(chan string)
	var wg sync.WaitGroup
	for range min(max(workers, 1), len(paths)) {
		wg.Go(func() {
			buf := make([]byte, warmBlockSize)
			for p := range queue {
				n, err := warmFile(ctx, p, buf)
				total.Add(n)
				if err != nil {
					cancel(err)
				}
			}
		})
	}
feed:
	for _, p := range paths {
		select {
		case queue <- p:
		case <-ctx.Done():
			break feed
		}
	}
	close(queue)
	wg.Wait()
	return total.Load(), context.Cause(ctx)
}

func warmFile(ctx context.Context, p string, buf []byte) (int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	adviseSequential(f)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := f.Read(buf)
		total += int64(n)
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}
