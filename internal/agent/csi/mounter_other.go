//go:build !linux

package csi

import "errors"

// Kernel mounts nothing outside Linux.
type Kernel struct{}

func (Kernel) BindReadOnly(string, string) error { return errors.ErrUnsupported }

func (Kernel) Unmount(string) error { return errors.ErrUnsupported }

func (Kernel) MountInfo() ([]byte, error) { return nil, errors.ErrUnsupported }

func (Kernel) MountNewVolume(string, string) error { return errors.ErrUnsupported }
