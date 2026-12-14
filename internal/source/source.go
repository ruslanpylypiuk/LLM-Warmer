// Package source defines where model bytes come from. Each origin's API lives only in its own subpackage.
package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

// Source serves byte ranges of manifest files.
type Source interface {
	// Open returns bytes [off, off+length) of f. The reader may return fewer bytes if the origin is short; callers check the count.
	Open(ctx context.Context, f manifest.File, off, length int64) (io.ReadCloser, error)
}

var (
	ErrUnauthorized = errors.New("source: unauthorized")
	ErrNotFound     = errors.New("source: not found")
)

// RetryableError marks a failure that may succeed if retried later, such as HTTP 429 or 5xx.
type RetryableError struct {
	Err error
	// After is the delay the origin asked for, or zero if it gave none.
	After time.Duration
}

func (e *RetryableError) Error() string {
	if e.After > 0 {
		return fmt.Sprintf("%v (retry after %v)", e.Err, e.After)
	}
	return e.Err.Error()
}

func (e *RetryableError) Unwrap() error { return e.Err }
