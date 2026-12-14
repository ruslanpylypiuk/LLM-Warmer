//go:build !linux

package nodecache

import "errors"

// ProbeDisk fails: it needs O_DIRECT, which only Linux has.
func ProbeDisk(string) (int64, error) {
	return 0, errors.New("disk probe needs O_DIRECT, which only Linux has")
}
