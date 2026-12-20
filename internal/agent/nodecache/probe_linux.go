package nodecache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// statfs is unix.Statfs, replaced in tests.
var statfs = unix.Statfs

// ProbeDisk measures sequential read throughput of the filesystem holding dir, past the page cache, in bytes per
// second. It needs O_DIRECT, so it fails on filesystems without it. It writes no probe file unless twice its size is
// free, so it never fills the filesystem.
func ProbeDisk(dir string) (int64, error) {
	// O_DIRECT needs block-aligned buffers; an anonymous mapping is page-aligned.
	buf, err := unix.Mmap(-1, 0, diskProbeBlock*diskProbeStreams, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return 0, err
	}
	defer unix.Munmap(buf)
	p := filepath.Join(dir, diskProbeName)
	if fi, err := os.Stat(p); err != nil || fi.Size() != diskProbeBytes {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, err
		}
		var st unix.Statfs_t
		if err := statfs(dir, &st); err != nil {
			return 0, err
		}
		if free := int64(st.Bavail) * int64(st.Bsize); free < 2*diskProbeBytes {
			return 0, fmt.Errorf("disk probe: %d bytes free in %s, want at least %d", free, dir, 2*diskProbeBytes)
		}
		if err := writeProbe(p, buf[:diskProbeBlock]); err != nil {
			return 0, err
		}
	}
	f, err := os.OpenFile(p, os.O_RDONLY|unix.O_DIRECT, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var bps int64
	for start := time.Now(); bps == 0 || time.Since(start) < diskProbeMinTime; {
		pass := time.Now()
		if err := readProbe(f, buf); err != nil {
			return 0, err
		}
		bps = bytesPerSecond(diskProbeBytes, time.Since(pass))
	}
	return bps, nil
}

// readProbe reads the probe file once, as diskProbeStreams sequential readers over equal parts.
func readProbe(f *os.File, buf []byte) error {
	var g errgroup.Group
	part := int64(diskProbeBytes / diskProbeStreams)
	for i := range diskProbeStreams {
		block := buf[i*diskProbeBlock : (i+1)*diskProbeBlock]
		g.Go(func() error {
			for off := int64(i) * part; off < int64(i+1)*part; off += diskProbeBlock {
				if _, err := f.ReadAt(block, off); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return g.Wait()
}

// writeProbe writes the probe file with O_DIRECT, so it takes no page cache. The bytes are not zeros, which a
// device or filesystem could skip storing. It removes the file if it fails.
func writeProbe(p string, block []byte) (err error) {
	for i := range block {
		block[i] = byte(i*131 + 7)
	}
	defer func() {
		if err != nil {
			os.Remove(p)
		}
	}()
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|unix.O_DIRECT, 0o644)
	if err != nil {
		return err
	}
	for off := int64(0); off < diskProbeBytes; off += diskProbeBlock {
		if _, err := f.WriteAt(block, off); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	return errors.Join(f.Sync(), f.Close())
}
