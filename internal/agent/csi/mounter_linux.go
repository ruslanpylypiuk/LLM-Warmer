package csi

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Kernel mounts with the mount API of Linux 5.12 and later, which needs CAP_SYS_ADMIN in the host's mount namespace.
type Kernel struct{}

// BindReadOnly clones source as a detached mount, makes the clone read-only, nosuid and nodev, and only then attaches
// it at target. A bind followed by a remount would not do: the bind propagates to the kubelet's mount namespace at
// once, and the remount's flags stay in the agent's, so the host would see a writable copy.
func (Kernel) BindReadOnly(source, target string) error {
	fd, err := unix.OpenTree(unix.AT_FDCWD, source, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return fmt.Errorf("clone %s: %w", source, err)
	}
	defer unix.Close(fd)
	attr := unix.MountAttr{Attr_set: unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV}
	if err := unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH, &attr); err != nil {
		return fmt.Errorf("make the clone of %s read-only: %w", source, err)
	}
	if err := unix.MoveMount(fd, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return fmt.Errorf("attach %s at %s: %w", source, target, err)
	}
	return nil
}

func (Kernel) Unmount(target string) error {
	if err := unix.Unmount(target, 0); err != nil {
		return fmt.Errorf("unmount %s: %w", target, err)
	}
	return nil
}

func (Kernel) MountInfo() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }
