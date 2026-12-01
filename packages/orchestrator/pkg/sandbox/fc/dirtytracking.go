package fc

import (
	"fmt"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// KVM 的 arm64 硬件脏状态跟踪能力号。x/sys/unix 里没有这两个常量，而且
// KVM_CHECK_EXTENSION 的参数是按值传的能力号，所以这里都写出来。
const (
	kvmCapArmHWDirtyStateTrack = 502
	kvmCheckExtension          = 0xAE03 // _IO(KVMIO, 0x03)
)

// trackDirtyPages decides whether a VM started from the Firecracker binary at fcPath arms dirty page tracking.
//
// Only the Diff snapshots of a sandbox-local checkpoint need it. It slows VM start and resume even where KVM tracks
// dirty state in hardware (arm64 HDBSS, capability 502); elsewhere every first write to a clean page is a VM exit.
//
// FC_TRACK_DIRTY_PAGES=true arms it for every VM and any other value for none. Unset, it is armed with the KVM
// capability and a binary with the checkpoint API (FCSupportsCheckpoints, cached per path, read only when needed).
func trackDirtyPages(host DirtyTrackingHost, fcPath string) bool {
	if host.EnvSet {
		return host.Env == "true"
	}

	return host.Hardware && checkpointFirecrackerProbe(fcPath)
}

const trackDirtyPagesEnv = "FC_TRACK_DIRTY_PAGES"

// The two probes behind the decision, replaced in tests.
var (
	hardwareDirtyTrackingProbe = hardwareDirtyTracking
	checkpointFirecrackerProbe = FCSupportsCheckpoints
)

// DirtyTrackingHost is the part of the dirty page tracking decision shared by every VM on this node.
type DirtyTrackingHost struct {
	// EnvSet reports whether FC_TRACK_DIRTY_PAGES is set; Env is its value.
	EnvSet bool
	Env    string
	// Hardware reports whether KVM tracks guest dirty state in hardware (capability 502).
	Hardware bool
}

var dirtyTrackingHost = sync.OnceValue(probeDirtyTrackingHost)

func probeDirtyTrackingHost() DirtyTrackingHost {
	raw, ok := os.LookupEnv(trackDirtyPagesEnv)

	return DirtyTrackingHost{EnvSet: ok, Env: raw, Hardware: hardwareDirtyTrackingProbe()}
}

func dirtyTrackingReason(host DirtyTrackingHost) string {
	switch {
	case host.EnvSet && host.Env == "true":
		return fmt.Sprintf("%s=%q: on for every VM", trackDirtyPagesEnv, host.Env)
	case host.EnvSet:
		return fmt.Sprintf("%s=%q: off for every VM", trackDirtyPagesEnv, host.Env)
	case host.Hardware:
		return "hardware dirty state tracking present (KVM capability 502): on for VMs whose Firecracker binary supports checkpoints (dirty_bitmap_path), off for the others"
	default:
		return "no hardware dirty state tracking; software tracking costs a VM exit per clean page: off for every VM"
	}
}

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

// TrackDirtyPagesEnabled reports whether a VM started from the Firecracker binary at fcPath gets dirty page tracking.
func TrackDirtyPagesEnabled(fcPath string) bool {
	return trackDirtyPages(dirtyTrackingHost(), fcPath)
}

// TrackDirtyPagesHost returns what the decision takes from the host.
func TrackDirtyPagesHost() DirtyTrackingHost { return dirtyTrackingHost() }

// TrackDirtyPagesReason says, for the logs, how TrackDirtyPagesEnabled decides on this node.
func TrackDirtyPagesReason() string { return dirtyTrackingReason(dirtyTrackingHost()) }
