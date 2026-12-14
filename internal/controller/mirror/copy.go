package mirror

import (
	"context"
	"fmt"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/source/s3"
)

const DefaultCopyWorkers = 4

type CopyStats struct {
	// Blobs counts the distinct blobs of the manifest, Uploaded the ones this run uploaded.
	Blobs, Uploaded int
	UploadedBytes   int64
}

// Copy uploads every blob of m that dst lacks, streaming each from src as one read and up to workers at a time.
// Files with the same digest share a blob, which is uploaded once. A blob present in dst is skipped, so a run after
// a crash or a finished run uploads only what is missing.
func Copy(ctx context.Context, m manifest.Manifest, src source.Source, dst *s3.Bucket, workers int) (CopyStats, error) {
	blobs := map[manifest.Digest]manifest.File{}
	for _, f := range m.Files() {
		blobs[f.Digest] = f
	}
	var uploaded, uploadedBytes atomic.Int64
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(max(workers, 1))
	for _, f := range blobs {
		g.Go(func() error {
			has, err := dst.Has(ctx, f)
			if err != nil || has {
				return err
			}
			r, err := src.Open(ctx, f, 0, f.Size)
			if err != nil {
				return fmt.Errorf("mirror: read %s: %w", f.Path, err)
			}
			defer r.Close()
			if err := dst.Put(ctx, f, r); err != nil {
				return fmt.Errorf("mirror: upload %s: %w", f.Path, err)
			}
			uploaded.Add(1)
			uploadedBytes.Add(f.Size)
			return nil
		})
	}
	err := g.Wait()
	return CopyStats{Blobs: len(blobs), Uploaded: int(uploaded.Load()), UploadedBytes: uploadedBytes.Load()}, err
}
