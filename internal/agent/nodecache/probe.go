package nodecache

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
)

const (
	// diskProbeName is the probe file in the store root. It is written once and kept, so a restart only reads it.
	diskProbeName  = ".probe"
	diskProbeBytes = 1 << 30
	diskProbeBlock = 1 << 20
	// diskProbeStreams is how many sequential O_DIRECT readers share the file, as store.Warm reads several files at
	// once.
	diskProbeStreams = 4
	// diskProbeMinTime is how long the probe keeps re-reading its file before it reports the last pass. The g5.2xlarge
	// instance-store NVMe reads the first GiB or so after an idle spell at up to 770 MB/s, then sustains 340 MB/s, and
	// a model warm lasts far longer than the burst.
	diskProbeMinTime = 8 * time.Second
	mirrorProbeBytes = 512 << 20
)

// DiskProbed reports whether ProbeDisk measured the filesystem holding dir before. It leaves its file there, so a store
// on another device, or on a disk wiped since, has none.
func DiskProbed(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, diskProbeName))
	return err == nil && fi.Size() == diskProbeBytes
}

// probeMirror reads up to mirrorProbeBytes of f from src as `streams` concurrent ranged reads, the way a fetch reads,
// and returns bytes per second.
func probeMirror(ctx context.Context, src source.Source, f manifest.File, streams int) (int64, error) {
	n := min(f.Size, mirrorProbeBytes)
	if n == 0 {
		return 0, fmt.Errorf("probe mirror: %s is empty", f.Path)
	}
	part := (n + int64(streams) - 1) / int64(streams)
	g, ctx := errgroup.WithContext(ctx)
	start := time.Now()
	for off := int64(0); off < n; off += part {
		g.Go(func() error {
			want := min(part, n-off)
			r, err := src.Open(ctx, f, off, want)
			if err != nil {
				return err
			}
			defer r.Close()
			got, err := io.Copy(io.Discard, r)
			if err == nil && got != want {
				err = fmt.Errorf("probe mirror: %s [%d, +%d): read %d bytes", f.Path, off, want, got)
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return 0, err
	}
	return bytesPerSecond(n, time.Since(start)), nil
}

func bytesPerSecond(n int64, d time.Duration) int64 {
	return int64(float64(n) / max(d.Seconds(), 1e-6))
}
