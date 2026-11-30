package fc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"go.uber.org/zap"
)

// fcTapFDEnv names the inherited tap queue fd for Firecracker builds that support it.
const fcTapFDEnv = "FC_TAP_FD"

// helperGoMaxProcsEnv runs fc-netns-exec on the start chain with a single P. The
// helper makes a few system calls and execs Firecracker; with GOMAXPROCS
// defaulting to the host core count (384 on the 950) its runtime starts dozens
// of threads that wake each other and spin, about 40 ms per helper at 100
// concurrent starts. Firecracker does not read the variable.
const helperGoMaxProcsEnv = "GOMAXPROCS=1"

// mountPrivateEnv tells fc-netns-exec --prepare-vm that the current mount
// namespace was copied from the private holder, so it can skip mount
// --make-rprivate /; an older helper ignores it and runs the mount as before.
const mountPrivateEnv = "E2B_FC_MOUNT_PRIVATE"

// E2B_FC_SLIM_MOUNT_NS=1 makes the pinned mount namespace cheaper to copy at
// every start: the holder also drops the system mounts Firecracker never uses,
// the copy keeps the holder's private propagation instead of making it private
// again, and the helper skips its mount --make-rprivate /. Each step otherwise
// walks the mount table under the global namespace_sem. The default holder
// only drops /run/netns.
var slimMountNS = os.Getenv("E2B_FC_SLIM_MOUNT_NS") == "1"

// directHelperEnv set to 1/true makes the orchestrator start the helper of the
// --prepare-vm chain directly, and the helper enters the pinned mount namespace
// itself with -mntns and copies a private one from it, saving nsenter and
// unshare. Off by default; when the helper probe finds no support, the chain
// stays nsenter → unshare → helper.
const directHelperEnv = "E2B_FC_DIRECT_HELPER"

func directHelperEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(directHelperEnv))) {
	case "1", "true", "yes", "on":
		return true
	}

	return false
}

// fcTapFDSupport caches whether a Firecracker binary reads FC_TAP_FD, per path,
// size and modification time, so a binary replaced in place is checked again.
// Builds without the inherited tap queue share the upstream version number, so
// the binary itself is the only reliable source.
var fcTapFDSupport sync.Map

type fcBinaryKey struct {
	path  string
	size  int64
	mtime int64
}

// binaryProbe is the cached answer for one binary. Concurrent starts wait for
// the one read of the binary instead of each reading it.
type binaryProbe struct {
	once  sync.Once
	found bool
}

func firecrackerTakesTapFD(path string) bool {
	return firecrackerHas(&fcTapFDSupport, path, fcTapFDEnv)
}

// firecrackerHas reports whether the Firecracker binary at path contains
// marker, remembering the answer in cache by path, size and mtime, so a binary
// replaced in place is read again, and reading each binary once however many
// starts ask at the same time.
func firecrackerHas(cache *sync.Map, path, marker string) bool {
	info, err := os.Stat(path)
	if err != nil {
		// Do not cache: a missing binary fails the start anyway.
		return false
	}
	key := fcBinaryKey{path: path, size: info.Size(), mtime: info.ModTime().UnixNano()}
	v, ok := cache.Load(key)
	if !ok {
		v, _ = cache.LoadOrStore(key, &binaryProbe{})
	}
	probe := v.(*binaryProbe)
	probe.once.Do(func() {
		data, err := os.ReadFile(path)
		if err != nil {
			// Do not cache a failed read either: the next start reads again.
			cache.CompareAndDelete(key, probe)

			return
		}
		probe.found = bytes.Contains(data, []byte(marker))
	})

	return probe.found
}

// holderScriptDefault only drops /run/netns: the holder without
// E2B_FC_SLIM_MOUNT_NS.
const holderScriptDefault = `umount -l /run/netns 2>/dev/null
read _ || true`

// holderScript unmounts /run/netns, then the system mounts FC never uses
// (docker, including the overlay2 mounts of a data root moved away from
// /var/lib/docker, nomad's secrets/private, cgroup, debugfs and so on), and then
// blocks reading stdin. Every sandbox's unshare copies this table under the global
// namespace_sem write lock, and every copied mount allocates and zeroes per-CPU
// counters sized by the CPU count, so on 384 cores the smaller the table the
// better; the Go runtime reading mountinfo at startup also no longer generates
// a cgroup path for each mount (taking the global css_set_lock).
const holderScript = `umount -l /run/netns 2>/dev/null
awk '$5 ~ "^/(var/lib/docker|run/docker)/|/overlay2/[^/]+/merged$|/alloc/[^/]+/[^/]+/(secrets|private)$|^/sys/fs/cgroup(/|$)|^/sys/kernel/(debug|tracing|security|config)(/|$)|^/sys/fs/(bpf|selinux|fuse)(/|$)|^/sys/firmware/|^/proc/sys/fs/binfmt_misc$|^/boot(/|$)" {print $5}' /proc/self/mountinfo | sort -r | while read -r m; do umount -l "$m" 2>/dev/null; done
read _ || true`

// takeTapQueue takes the TAP queue the tap keeper may hold for the slot
// (E2B_TAP_HOLD); only the pinned mount namespace start chain hands it to
// Firecracker. A Firecracker that ignores FC_TAP_FD opens the tap by name, so
// the keeper drops the queue first; it is held again when the slot returns to
// the pool. Without a held queue the Firecracker binary is not read.
func takeTapQueue(ctx context.Context, slot *network.Slot, fcPath string) *os.File {
	if slot == nil || !slot.HoldsTapQueue() {
		return nil
	}
	if firecrackerTakesTapFD(fcPath) {
		return slot.TakeTapQueue()
	}
	slot.ReleaseHeldTap(ctx)
	fallback.Note(ctx, "network.tap_hold", "firecracker")

	return nil
}

// dropTapQueue gives a taken TAP queue back for a start that does not hand it
// to Firecracker, so that Firecracker can open this single-queue TAP by name.
func dropTapQueue(ctx context.Context, slot *network.Slot, tapQueue *os.File) {
	if tapQueue != nil {
		tapQueue.Close()
		slot.ReleaseHeldTap(ctx)
	}
}

// slimStartCommand returns the start command through the pinned mount
// namespace, cmd unless one of these is on. With E2B_FC_DIRECT_HELPER and the
// -mntns probe passing, the helper does the nsenter and unshare steps itself on
// its own locked thread (after unshare(CLONE_FS)), saving the start chain two
// execs: helper -> firecracker. With the slim mount table the holder is already
// private, so the copied mount namespace is private too; unshare's default
// --propagation private would change it all again recursively under the global
// namespace_sem write lock.
func slimStartCommand(execCtx context.Context, cmd *exec.Cmd, pinPath, startScript string, prepArgv []string, prepareVMOK, directOK bool) *exec.Cmd {
	usePrep := len(prepArgv) > 0 && prepareVMOK && prepareVMEnabled()
	if usePrep && directOK {
		// prepArgv holds the helper, --prepare-vm and the remaining arguments;
		// -mntns goes right after --prepare-vm.
		return exec.CommandContext(execCtx, prepArgv[0], append([]string{prepArgv[1], "-mntns", pinPath}, prepArgv[2:]...)...)
	}
	if !slimMountNS {
		return cmd
	}
	unshare := []string{"unshare", "-m", "--propagation", "unchanged", "--"}
	inner := append(slices.Clone(unshare), "bash", "-c", startScript)
	if usePrep {
		inner = append(slices.Clone(unshare), prepArgv...)
	}

	return exec.CommandContext(execCtx, "nsenter", append([]string{"--mount=" + pinPath}, inner...)...)
}

// extendStartCommand adds to a start command through the pinned mount
// namespace the helper's GOMAXPROCS, the slim mount table marker and a taken
// TAP queue, and returns the function that closes the parent's copies, once:
// after the start (configure) or, for a Firecracker never started, from the
// sandbox cleanup (ReleaseStartFiles). The queue is fd 4 in the child;
// fc-netns-exec only closes the netns fd 3 before its exec.
func extendStartCommand(cmd *exec.Cmd, netnsFile, tapQueue *os.File) func() {
	cmd.Env = append(cmd.Env, helperGoMaxProcsEnv)
	if slimMountNS {
		cmd.Env = append(cmd.Env, mountPrivateEnv+"=1")
	}
	if tapQueue == nil {
		return sync.OnceFunc(func() { netnsFile.Close() })
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, tapQueue)
	cmd.Env = append(cmd.Env, fcTapFDEnv+"=4", fmt.Sprintf("FC_TAP_OFFLOAD=%d", network.TapQueueOffload))

	return sync.OnceFunc(func() {
		netnsFile.Close()
		tapQueue.Close()
	})
}

// ReleaseStartFiles closes the parent's copies of the descriptors given to the
// start chain (the netns and a TAP queue taken from the tap keeper) when
// Firecracker is never started, e.g. a resume that fails between NewProcess
// and Resume. Left open, the netns fd keeps the namespace alive and the TAP
// queue stays attached to the slot's multi-queue TAP, where the kernel would
// steer part of the next sandbox's traffic to a queue nobody reads. After a
// start the copies are already closed and this does nothing.
func (p *Process) ReleaseStartFiles() {
	if p.closeNetnsFD != nil {
		p.closeNetnsFD()
	}
}

// holderScriptFor is the script of the process holding the pinned mount
// namespace: with the slim mount table it also drops the mounts a sandbox does
// not need.
func holderScriptFor() string {
	if slimMountNS {
		return holderScript
	}

	return holderScriptDefault
}

// probeDirectHelper checks, with E2B_FC_DIRECT_HELPER on, whether the helper can
// enter the pinned mount namespace itself with -mntns, and records what the
// setup probes found for this helper binary (startHelperCaps).
func probeDirectHelper(ctx context.Context, helper, nsPath string) {
	defer recordHelperCaps(helper)

	if !pinnedMountNS.prepareVMOK || !prepareVMEnabled() || !directHelperEnabled() {
		return
	}
	directProbe := exec.CommandContext(ctx, helper, "--prepare-vm", "-mntns", nsPath, "--probe")
	if out, err := directProbe.CombinedOutput(); err != nil {
		zap.L().Warn("helper cannot enter the pinned mount namespace itself, keeping nsenter and unshare", zap.String("helper", helper), zap.Error(err), zap.String("output", strings.TrimSpace(string(out))))
	} else {
		pinnedMountNS.directOK = true
		zap.L().Info("helper enters the pinned mount namespace itself, nsenter and unshare dropped from the start chain", zap.String("helper", helper))
	}
}

// helperCaps is what the --prepare-vm and -mntns probes found for the helper
// binary they ran against.
type helperCaps struct {
	key       fcBinaryKey
	prepareVM bool
	direct    bool
}

var helperProbes struct {
	mu   sync.Mutex
	caps atomic.Pointer[helperCaps]
}

// helperProbeTimeout bounds one probe run of a replaced helper.
const helperProbeTimeout = 5 * time.Second

func helperBinaryKey(path string) (fcBinaryKey, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return fcBinaryKey{}, false
	}

	return fcBinaryKey{path: path, size: info.Size(), mtime: info.ModTime().UnixNano()}, true
}

// recordHelperCaps keeps what the setup probes found for the helper at path.
func recordHelperCaps(helper string) {
	key, ok := helperBinaryKey(helper)
	if !ok {
		key = fcBinaryKey{path: helper}
	}
	helperProbes.caps.Store(&helperCaps{key: key, prepareVM: pinnedMountNS.prepareVMOK, direct: pinnedMountNS.directOK})
}

// startHelperCaps reports whether a start may run the helper's --prepare-vm
// chain and let the helper enter the pinned mount namespace itself (-mntns).
// The setup probed the binary at the path once; one replaced in place since,
// by an upgrade or a rollback of the helper while the orchestrator runs, is
// probed again before a start uses it. An older helper exits on an unknown
// -mntns, so every start would otherwise fail until the orchestrator restarts.
// One start probes, the others wait for its answer.
func startHelperCaps(helper, nsPath string) (prepareVM, direct bool) {
	caps := helperProbes.caps.Load()
	if caps == nil {
		return pinnedMountNS.prepareVMOK, pinnedMountNS.directOK
	}
	key, ok := helperBinaryKey(helper)
	if !ok || key == caps.key {
		return caps.prepareVM, caps.direct
	}

	helperProbes.mu.Lock()
	defer helperProbes.mu.Unlock()
	if caps = helperProbes.caps.Load(); caps.key == key {
		return caps.prepareVM, caps.direct
	}

	ctx, cancel := context.WithTimeout(context.Background(), helperProbeTimeout)
	defer cancel()
	next := &helperCaps{key: key}
	if out, err := exec.CommandContext(ctx, helper, "--prepare-vm", "--probe").CombinedOutput(); err != nil {
		zap.L().Warn("replaced helper does not support --prepare-vm, falling back to the bash start script",
			zap.String("helper", helper), zap.Error(err), zap.String("output", strings.TrimSpace(string(out))))
	} else {
		next.prepareVM = true
	}
	if next.prepareVM && prepareVMEnabled() && directHelperEnabled() {
		if out, err := exec.CommandContext(ctx, helper, "--prepare-vm", "-mntns", nsPath, "--probe").CombinedOutput(); err != nil {
			zap.L().Warn("replaced helper cannot enter the pinned mount namespace itself, keeping nsenter and unshare",
				zap.String("helper", helper), zap.Error(err), zap.String("output", strings.TrimSpace(string(out))))
		} else {
			next.direct = true
		}
	}
	zap.L().Warn("the netns exec helper binary was replaced while the orchestrator runs; probed it again",
		zap.String("helper", helper), zap.Bool("prepare_vm", next.prepareVM), zap.Bool("direct", next.direct))
	helperProbes.caps.Store(next)

	return next.prepareVM, next.direct
}
