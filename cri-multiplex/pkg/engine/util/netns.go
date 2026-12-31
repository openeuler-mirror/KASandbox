package util

import (
	"errors"
	"fmt"
	"path/filepath"
	goruntime "runtime"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// netnsDir is where the netns package keeps named namespaces.
const netnsDir = "/run/netns"

// OnNetNSThread runs f, which may move its thread to another netns, on a thread of its own and moves the thread back
// afterwards. netns.NewNamed switches the netns also when it fails.
func OnNetNSThread(f func() error) error {
	done := make(chan error, 1)
	go func() {
		goruntime.LockOSThread()
		host, err := netns.Get()
		if err != nil {
			goruntime.UnlockOSThread()
			done <- fmt.Errorf("get host netns: %w", err)
			return
		}
		defer host.Close()
		err = f()
		if setErr := netns.Set(host); setErr != nil {
			// Still locked, the thread ends with this goroutine instead of serving others in the wrong netns.
			done <- errors.Join(err, fmt.Errorf("restore host netns: %w", setErr))
			return
		}
		goruntime.UnlockOSThread()
		done <- err
	}()
	return <-done
}

// DeleteNamedNetNS removes a named netns. An interrupted create or delete can leave the file without its mount, which
// umount refuses with EINVAL. Such a file is unlinked; the kernel does not unlink a mount point.
func DeleteNamedNetNS(name string) error {
	err := netns.DeleteNamed(name)
	if errors.Is(err, unix.EINVAL) {
		return unix.Unlink(filepath.Join(netnsDir, name))
	}
	return err
}

// setLoopbackUp brings lo up in the netns of the calling thread.
func setLoopbackUp() error {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return err
	}
	return netlink.LinkSetUp(lo)
}
