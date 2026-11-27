//go:build linux

package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// enterMountNS moves the current thread (main has called LockOSThread) into the
// mount namespace at path and then copies a private one from it, the same as an
// outer `nsenter --mount=<path> unshare -m --propagation unchanged`. The kernel
// only lets a thread whose fs_struct is not shared setns into a mount
// namespace, so it first calls unshare(CLONE_FS). The rest of the prepare chain
// and the exec run on this thread, and firecracker runs in the copied mount
// namespace.
func enterMountNS(path string) error {
	if err := unix.Unshare(unix.CLONE_FS); err != nil {
		return fmt.Errorf("unshare(CLONE_FS): %w", err)
	}

	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open mount namespace %q: %w", path, err)
	}
	defer unix.Close(fd)

	if err := unix.Setns(fd, unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("setns(%q, CLONE_NEWNS): %w", path, err)
	}

	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("unshare(CLONE_NEWNS): %w", err)
	}

	return nil
}

// enterPrepareMountNS enters the mount namespace given with --prepare-vm -mntns,
// if any, and exits on failure.
func enterPrepareMountNS(mntns string) {
	if mntns == "" {
		return
	}
	if err := enterMountNS(mntns); err != nil {
		fmt.Fprintf(os.Stderr, "fc-netns-exec: prepare-vm: %v\n", err)
		os.Exit(1)
	}
}
