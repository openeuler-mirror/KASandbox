package fc

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// KVM 的 arm64 硬件脏状态跟踪能力号。x/sys/unix 里没有这两个常量，而且
// KVM_CHECK_EXTENSION 的参数是按值传的能力号，所以这里都写出来。
const (
	kvmCapArmHWDirtyStateTrack = 502
	kvmCheckExtension          = 0xAE03 // _IO(KVMIO, 0x03)
)

// trackDirtyPagesEnabled decides whether every microVM this orchestrator
// starts arms dirty page tracking. That is what lets Firecracker produce Diff
// snapshots, and therefore what makes an incremental checkpoint incremental:
// with it off every checkpoint silently copies all of guest memory instead,
// which on a 2 GiB sandbox is the difference between 40 MiB and 2 GiB written,
// and between tens of milliseconds and a second and a half.
//
// FC_DIRTY_TRACKING is the single switch, read by this process and by
// Firecracker itself, so one line of .env picks both halves of the behavior:
// whether tracking is armed at all (this side) and which backend arms it
// (Firecracker's side). Values, case-insensitive:
//
//	auto      the default: armed only where the CPU tracks dirty state
//	          itself (arm64 HDBSS, KVM capability 502), because there arming
//	          is close to free; Firecracker tries the hardware and falls
//	          back to write-protect
//	hardware  tracking always armed and the hardware backend demanded:
//	          a host without it fails every sandbox at VM setup with a
//	          named error (Firecracker's HdbssRequired), the fail-fast
//	          granularity FC_HDBSS_REQUIRED has always had
//	software  armed everywhere, hardware attempt skipped: the
//	          write-protect backend on any host — the setting for a host
//	          without HDBSS that wants incremental checkpoints
//	off       never armed: every checkpoint is a full capture
//
// Set, it overrides the legacy switches entirely. An unrecognized value
// is ignored as if unset and says so in the reason string — the tolerance
// the legacy switches have always spelled, because a typo must not cost
// the node its sandboxes; the reason is where it is findable instead.
//
// The legacy switches predate it and keep their meaning for deployments
// that already spell them:
//
// FC_TRACK_DIRTY_PAGES forces the answer either way, overriding
// FC_ENABLE_HDBSS: "1"/"true" arms it — the repo's boolean spellings,
// the ones FC_ENABLE_HDBSS parses — and "0"/"false" or any other value
// leaves it off, the exact-match rule this switch always had. Left unset
// it follows the hardware, because the cost
// does: on a host that tracks dirty state itself arming is close to free,
// so it defaults on; where it does not, the kernel write-protects every
// clean page and takes a VM exit on its first write, a pure loss for
// sandboxes that never checkpoint, so it defaults off.
//
// FC_ENABLE_HDBSS gates the hardware route alone, for a host that has it
// but should not use it (A/B-ing its cost, or a kernel whose HDBSS
// misbehaves): "1"/"true" makes the hardware default explicit, "0"/"false"
// suppresses it — tracking then stays off, because the write-protect
// fallback is a loss this switch must not silently opt anyone into;
// forcing tracking on a host without HDBSS is FC_TRACK_DIRTY_PAGES's job.
// Unset, or an unrecognized value, keeps the hardware default.
var trackDirtyPagesEnabled, trackDirtyPagesReason = resolveTrackDirtyPages()

func resolveTrackDirtyPages() (bool, string) {
	if raw, ok := os.LookupEnv("FC_DIRTY_TRACKING"); ok {
		switch mode := strings.ToLower(strings.TrimSpace(raw)); mode {
		case "auto":
			if hardwareDirtyTracking() {
				return true, "FC_DIRTY_TRACKING=auto: hardware dirty state tracking present (KVM capability 502)"
			}
			return false, "FC_DIRTY_TRACKING=auto: no hardware dirty state tracking (KVM capability 502 absent); software tracking stays off unless asked for"
		case "hardware":
			// The demand is enforced per VM by Firecracker (HdbssRequired)
			// — the fail-fast granularity FC_HDBSS_REQUIRED has always had.
			// A wrong host costs its sandboxes a named error, not the node
			// a restart loop.
			if hardwareDirtyTracking() {
				return true, "FC_DIRTY_TRACKING=hardware: hardware dirty state tracking required and present"
			}
			return true, "FC_DIRTY_TRACKING=hardware: demanded, but this host has no hardware dirty state tracking (KVM capability 502 absent); every sandbox fails at VM setup until the host or the switch changes"
		case "software":
			return true, "FC_DIRTY_TRACKING=software: write-protect tracking armed on every VM, hardware attempt skipped"
		case "off":
			return false, "FC_DIRTY_TRACKING=off: no dirty page tracking, checkpoints fall back to full captures"
		default:
			// A misspelling keeps the unset default rather than acting on a
			// guess about what was meant — exactly the rule the legacy
			// switches spell — but the reason names the ignored value, so
			// the typo is findable instead of silent.
			on, why := resolveTrackDirtyPagesLegacy()
			return on, fmt.Sprintf("FC_DIRTY_TRACKING=%q is not one of auto, hardware, software, off; ignored as if unset — %s", raw, why)
		}
	}

	return resolveTrackDirtyPagesLegacy()
}

// resolveTrackDirtyPagesLegacy is the pre-FC_DIRTY_TRACKING decision chain:
// FC_TRACK_DIRTY_PAGES overrides, then FC_ENABLE_HDBSS gates the hardware
// route, then the hardware default.
func resolveTrackDirtyPagesLegacy() (bool, string) {
	if raw, ok := os.LookupEnv("FC_TRACK_DIRTY_PAGES"); ok {
		// The repo's boolean spellings, the same ones FC_ENABLE_HDBSS and
		// E2B_DIRECT_REVERT_MEM parse, so a "1" written beside them means
		// on here too instead of a silent off with full-capture
		// checkpoints. A value outside both spellings keeps the
		// exact-match rule this switch always had rather than acting on
		// a guess.
		on, known := envBool(raw)
		if !known {
			on = raw == "true"
		}

		return on, fmt.Sprintf("FC_TRACK_DIRTY_PAGES=%q", raw)
	}

	if raw, ok := os.LookupEnv("FC_ENABLE_HDBSS"); ok {
		if on, known := envBool(raw); known {
			if !on {
				return false, fmt.Sprintf("FC_ENABLE_HDBSS=%q: hardware dirty state tracking suppressed; checkpoints fall back to full captures", raw)
			}

			if hardwareDirtyTracking() {
				return true, fmt.Sprintf("FC_ENABLE_HDBSS=%q: hardware dirty state tracking present (KVM capability 502)", raw)
			}

			return false, fmt.Sprintf("FC_ENABLE_HDBSS=%q but the host has no hardware dirty state tracking (KVM capability 502 absent)", raw)
		}
		// An unrecognized value keeps the hardware default rather than
		// acting on a guess about what was meant.
	}

	if hardwareDirtyTracking() {
		return true, "hardware dirty state tracking present (KVM capability 502); armed for a Firecracker binary with the checkpoint API"
	}

	return false, "no hardware dirty state tracking; software tracking costs a VM exit per clean page"
}

// envBool parses this file's boolean switch spellings — "1"/"true" from
// the repo's switch convention and this file's siblings alike, "0"/"false"
// to turn it off. Anything else is reported as unknown so the caller keeps
// its own rule instead of guessing.
func envBool(raw string) (on, known bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	}

	return false, false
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

// TrackDirtyPagesEnabled reports whether VMs of the Firecracker binary at fcPath are started
// with dirty page tracking armed, which is what makes incremental (Diff)
// snapshots possible.
// Unless forced, only a binary with the checkpoint API gets it: tracking slows resumes, and only checkpoints take Diffs.
func TrackDirtyPagesEnabled(fcPath string) bool {
	return trackDirtyPagesEnabled && (dirtyTrackingForced() || FCSupportsCheckpoints(fcPath))
}

// dirtyTrackingForced reports whether an explicit switch asked for tracking
// as such — FC_TRACK_DIRTY_PAGES with any value, or FC_DIRTY_TRACKING in a
// position whose whole point is the tracking (hardware, software). Those arm
// tracking for any binary; auto and off leave the checkpoint-API gate to
// decide.
func dirtyTrackingForced() bool {
	if _, ok := os.LookupEnv("FC_TRACK_DIRTY_PAGES"); ok {
		return true
	}

	switch strings.ToLower(strings.TrimSpace(os.Getenv("FC_DIRTY_TRACKING"))) {
	case "hardware", "software":
		return true
	}

	return false
}

// TrackDirtyPagesReason explains how TrackDirtyPagesEnabled got its value. A
// deployment that quietly lost incremental checkpoints should be able to say
// why from its logs, instead of only being slow.
func TrackDirtyPagesReason() string { return trackDirtyPagesReason }
