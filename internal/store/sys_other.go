//go:build unix && !linux

package store

import "os"

func preallocate(f *os.File, size int64) error { return f.Truncate(size) }

func adviseSequential(*os.File) {}
