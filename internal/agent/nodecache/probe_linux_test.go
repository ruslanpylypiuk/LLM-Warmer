package nodecache

import (
	"errors"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// freeSpace makes ProbeDisk see free bytes on any filesystem.
func freeSpace(t *testing.T, free int64) {
	t.Helper()
	t.Cleanup(func() { statfs = unix.Statfs })
	statfs = func(path string, st *unix.Statfs_t) error {
		if err := unix.Statfs(path, st); err != nil {
			return err
		}
		st.Bsize = 4096
		st.Bavail = uint64(free / 4096)
		return nil
	}
}

func TestProbeSkipsAFilesystemWithLittleFreeSpace(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, diskProbeName)
	if err := os.WriteFile(p, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	freeSpace(t, 2*diskProbeBytes-4096)
	if bps, err := ProbeDisk(dir); err == nil {
		t.Fatalf("probed %d bytes/s with too little free space, want an error", bps)
	}
	if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat %s: %v, want the partial probe file from an earlier run removed and none written", p, err)
	}
}

func TestFailedProbeWriteLeavesNoFile(t *testing.T) {
	dir := t.TempDir()
	f, err := os.OpenFile(filepath.Join(dir, "direct"), os.O_CREATE|os.O_WRONLY|unix.O_DIRECT, 0o644)
	if err != nil {
		t.Skipf("%s has no O_DIRECT: %v", dir, err)
	}
	f.Close()
	freeSpace(t, 4*diskProbeBytes)

	// Writes past 8 MiB fail with EFBIG, as a full disk's fail with ENOSPC, without filling a disk.
	var old unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	t.Cleanup(func() { signal.Reset(syscall.SIGXFSZ) })
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: 8 << 20, Max: old.Max}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &old); err != nil {
			t.Error(err)
		}
	})

	if _, err := ProbeDisk(dir); !errors.Is(err, unix.EFBIG) {
		t.Fatalf("probe with an 8 MiB file size limit: %v, want EFBIG", err)
	}
	p := filepath.Join(dir, diskProbeName)
	if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat %s: %v, want no probe file after a failed write", p, err)
	}
}
