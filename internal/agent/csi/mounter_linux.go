package csi

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"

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

// MountNewVolume makes the filesystem with mke2fs, without a journal, since a crash loses the volume anyway, and with no
// blocks reserved for root, so the cap is the same for every user. orphan_file is off because Linux mounts it
// read-write only from 5.15, and the agent supports 5.12. Like BindReadOnly, it attaches the mount only once its root is
// open to every user and fill has written it, so neither the kubelet nor the pod ever sees it otherwise. A mount that is
// never attached goes when its descriptor is closed.
func (Kernel) MountNewVolume(image, target string, fill func(root *os.File) error) error {
	out, err := exec.Command("mke2fs", "-q", "-F", "-t", "ext4", "-O", "^has_journal,^orphan_file", "-m", "0", image).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mke2fs %s: %w: %s", image, err, bytes.TrimSpace(out))
	}
	loop, err := attachLoop(image)
	if err != nil {
		return err
	}
	// The device is set to clear itself at its last close, so from here the mount alone holds it.
	defer loop.Close()
	fsfd, err := unix.Fsopen("ext4", unix.FSOPEN_CLOEXEC)
	if err != nil {
		return fmt.Errorf("open an ext4 filesystem context: %w", err)
	}
	defer unix.Close(fsfd)
	if err := unix.FsconfigSetString(fsfd, "source", loop.Name()); err != nil {
		return fmt.Errorf("mount %s: %w", loop.Name(), err)
	}
	if err := unix.FsconfigCreate(fsfd); err != nil {
		return fmt.Errorf("mount %s: %w", loop.Name(), err)
	}
	mfd, err := unix.Fsmount(fsfd, unix.FSMOUNT_CLOEXEC, unix.MOUNT_ATTR_NOSUID|unix.MOUNT_ATTR_NODEV)
	if err != nil {
		return fmt.Errorf("mount %s: %w", loop.Name(), err)
	}
	defer unix.Close(mfd)
	fd, err := unix.Openat(mfd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open the root of %s: %w", loop.Name(), err)
	}
	root := os.NewFile(uintptr(fd), loop.Name())
	err = root.Chmod(0o777)
	if err != nil {
		root.Close()
		return fmt.Errorf("open the root of %s to every user: %w", loop.Name(), err)
	}
	err = fill(root)
	root.Close()
	if err != nil {
		return err
	}
	if err := unix.MoveMount(mfd, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return fmt.Errorf("attach %s at %s: %w", loop.Name(), target, err)
	}
	return nil
}

// attachLoop binds image to a free loop device with LOOP_CONFIGURE (Linux 5.8), which sets the autoclear flag in the
// same call, so no device is ever left bound to a volume that nothing mounts. Another process can take the device
// between LOOP_CTL_GET_FREE and LOOP_CONFIGURE, so it tries the next free one.
func attachLoop(image string) (*os.File, error) {
	backing, err := os.OpenFile(image, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer backing.Close()
	ctl, err := os.OpenFile("/dev/loop-control", os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer ctl.Close()
	cfg := unix.LoopConfig{Fd: uint32(backing.Fd()), Info: unix.LoopInfo64{Flags: unix.LO_FLAGS_AUTOCLEAR}}
	for range 8 {
		n, err := unix.IoctlRetInt(int(ctl.Fd()), unix.LOOP_CTL_GET_FREE)
		if err != nil {
			return nil, fmt.Errorf("find a free loop device: %w", err)
		}
		dev, err := openLoop(n)
		if err != nil {
			return nil, err
		}
		err = unix.IoctlLoopConfigure(int(dev.Fd()), &cfg)
		if err == nil {
			return dev, nil
		}
		dev.Close()
		if !errors.Is(err, unix.EBUSY) {
			return nil, fmt.Errorf("bind %s to %s: %w", image, dev.Name(), err)
		}
	}
	return nil, errors.New("every free loop device was taken before it could be bound")
}

// openLoop opens /dev/loop<n>, making the node first if it is missing. A container's /dev holds the devices that
// existed when it started, and LOOP_CTL_GET_FREE creates a device when none is free.
func openLoop(n int) (*os.File, error) {
	p := "/dev/loop" + strconv.Itoa(n)
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if !errors.Is(err, fs.ErrNotExist) {
		return f, err
	}
	b, err := os.ReadFile("/sys/block/loop" + strconv.Itoa(n) + "/dev")
	if err != nil {
		return nil, err
	}
	majS, minS, _ := strings.Cut(strings.TrimSpace(string(b)), ":")
	maj, err1 := strconv.ParseUint(majS, 10, 32)
	minor, err2 := strconv.ParseUint(minS, 10, 32)
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("device number of loop%d: %w", n, err)
	}
	if err := unix.Mknod(p, unix.S_IFBLK|0o600, int(unix.Mkdev(uint32(maj), uint32(minor)))); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("make %s: %w", p, err)
	}
	return os.OpenFile(p, os.O_RDWR, 0)
}

func (Kernel) Unmount(target string) error {
	if err := unix.Unmount(target, 0); err != nil {
		return fmt.Errorf("unmount %s: %w", target, err)
	}
	return nil
}

func (Kernel) MountInfo() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }
