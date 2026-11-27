package fc

import (
	"os"

	"golang.org/x/sys/unix"
)

// KVM 的 arm64 硬件脏状态跟踪能力号。x/sys/unix 里没有这两个常量，而且
// KVM_CHECK_EXTENSION 的参数是按值传的能力号，所以这里都写出来。
const (
	kvmCapArmHWDirtyStateTrack = 502
	kvmCheckExtension          = 0xAE03 // _IO(KVMIO, 0x03)
)

// hardwareDirtyTracking asks KVM whether this host tracks guest dirty state in
// hardware. KVM_CHECK_EXTENSION only queries: no VM is created and nothing is
// enabled, so this is safe to run at startup anywhere, including on a host
// with no /dev/kvm at all.
func hardwareDirtyTracking() bool {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()

	ret, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), kvmCheckExtension, kvmCapArmHWDirtyStateTrack)

	return errno == 0 && ret > 0
}

// TrackDirtyPagesEnabled reports whether a VM started from the Firecracker
// binary at fcPath gets dirty page tracking armed, which is what makes
// incremental (Diff) snapshots possible.
func TrackDirtyPagesEnabled(fcPath string) bool {
	return trackDirtyPages(dirtyTrackingHost(), fcPath)
}

// TrackDirtyPagesReason explains how TrackDirtyPagesEnabled decides on this
// orchestrator. A deployment that quietly lost incremental checkpoints should
// be able to say why from its logs, instead of only being slow.
func TrackDirtyPagesReason() string { return dirtyTrackingReason(dirtyTrackingHost()) }
