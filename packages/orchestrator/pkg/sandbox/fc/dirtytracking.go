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

// trackDirtyPages decides whether a VM started from the Firecracker binary at
// fcPath arms dirty page tracking.
//
// Dirty page tracking is what lets Firecracker produce Diff snapshots, and
// therefore what makes a sandbox-local checkpoint incremental: with it off
// every checkpoint copies all of guest memory instead, which on a 2 GiB
// sandbox is the difference between 40 MiB and 2 GiB written, and between
// tens of milliseconds and a second and a half. Nothing else uses it: pause
// and template builds take Full snapshots. Arming it is not free even where
// the CPU tracks dirty state itself (arm64 HDBSS, KVM capability 502); there
// it still makes VM start and resume measurably slower.
//
// So whether a VM gets it is decided per Firecracker binary:
//
//   - FC_TRACK_DIRTY_PAGES, when set, forces the answer for every VM: "true"
//     arms it, any other value does not;
//   - left unset, it is armed only when KVM reports capability 502 and the
//     sandbox's Firecracker binary has the checkpoint API
//     (FCSupportsCheckpoints). A binary without that API cannot take a local
//     checkpoint at all, so the tracking would buy nothing. Without hardware
//     support the kernel write-protects every clean page and takes a VM exit
//     on its first write, too high a price for sandboxes that may never
//     checkpoint, so it stays off there too.
//
// The host side (the variable and the KVM capability) is read once per
// orchestrator. The binary side is cached per binary path by
// FCSupportsCheckpoints, so starting a VM does not read the binary again, and
// it is only looked at when the answer depends on it.
func trackDirtyPages(host DirtyTrackingHost, fcPath string) bool {
	if host.EnvSet {
		return host.Env == "true"
	}

	return host.Hardware && checkpointFirecrackerProbe(fcPath)
}

// trackDirtyPagesEnv forces the dirty page tracking decision either way.
const trackDirtyPagesEnv = "FC_TRACK_DIRTY_PAGES"

// The two probes behind the decision, replaced in tests.
var (
	hardwareDirtyTrackingProbe = hardwareDirtyTracking
	checkpointFirecrackerProbe = FCSupportsCheckpoints
)

// DirtyTrackingHost is the part of the dirty page tracking decision that is
// the same for every VM on this orchestrator.
type DirtyTrackingHost struct {
	// EnvSet reports whether FC_TRACK_DIRTY_PAGES is set; Env is its value.
	EnvSet bool
	Env    string
	// Hardware reports whether KVM tracks guest dirty state in hardware
	// (capability 502).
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

// TrackDirtyPagesEnabled reports whether a VM started from the Firecracker
// binary at fcPath gets dirty page tracking armed, which is what makes
// incremental (Diff) snapshots possible.
func TrackDirtyPagesEnabled(fcPath string) bool {
	return trackDirtyPages(dirtyTrackingHost(), fcPath)
}

// TrackDirtyPagesHost returns what the decision takes from the host.
func TrackDirtyPagesHost() DirtyTrackingHost { return dirtyTrackingHost() }

// TrackDirtyPagesReason explains how TrackDirtyPagesEnabled decides on this
// orchestrator. A deployment that quietly lost incremental checkpoints should
// be able to say why from its logs, instead of only being slow.
func TrackDirtyPagesReason() string { return dirtyTrackingReason(dirtyTrackingHost()) }
