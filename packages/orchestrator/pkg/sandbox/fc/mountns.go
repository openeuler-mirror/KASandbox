package fc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// The start script needs its own mount namespace (it mounts a private tmpfs on
// the sandbox directory). Starting it with `unshare -m -- bash -c <script>`
// copies the whole host mount table for every sandbox. The host table grows
// with the netns pool (one nsfs mount per slot), the copy is serialized by the
// kernel's namespace lock, and every copy keeps references to the netns mounts
// that existed at that moment, so start latency gets worse with the number of
// mounts under high concurrency.
//
// Instead:
//  1. At startup the orchestrator creates a pinned minimal mount namespace: a
//     holder child unshares with private propagation and first unmounts
//     /run/netns in its own view (so it references no netns). Its mount table
//     is frozen from then on and does not grow with the host.
//  2. A sandbox starts with `nsenter -m <holder ns> unshare -m -- bash -c
//     <script>`: it enters the holder's namespace and unshares the sandbox's
//     private mount namespace from there, copying the small frozen table
//     instead of thousands of host entries, at a constant cost.
//  3. The orchestrator opens the target netns in the host view and passes it
//     through ExtraFiles (fd 3 in the child; E2B_FC_NETNS_FD tells
//     fc-netns-exec in the script to setns by fd), so the start does not rely
//     on /run/netns being visible in the new mount namespace.
//
// The holder lives as long as a pipe: its stdin is the read end of a pipe whose
// write end the orchestrator keeps open. When the orchestrator exits (SIGKILL
// included) the write end closes, the holder reads EOF and exits, with no pid
// file and no risk of killing an unrelated process. Pdeathsig is not used: in
// Go it is tied to the forking thread, whose exit would kill the holder.
//
// Go cannot setns(CLONE_NEWNS) itself: the kernel refuses mount namespace
// changes in a multi-threaded process. Any failure falls back to the plain
// `unshare -m` start and is logged once. E2B_FC_DIRECT_HELPER: see buildStartCommand.

// fcNetnsFDEnv matches netnsFDEnv in cmd/fc-netns-exec
const fcNetnsFDEnv = "E2B_FC_NETNS_FD"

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

// prepareVMEnv controls whether fc-netns-exec --prepare-vm replaces the bash
// preparation chain (mount, mkdir and ln processes become direct system calls
// in the helper). On by default, 0/false turns it off; a helper that fails the
// probe also falls back to the script.
const prepareVMEnv = "E2B_FC_PREPARE_VM"

// directHelperEnv set to 1/true makes the orchestrator start the helper of the
// --prepare-vm chain directly, and the helper enters the pinned mount namespace
// itself with -mntns and copies a private one from it, saving nsenter and
// unshare. Off by default; when the helper probe finds no support, the chain
// stays nsenter → unshare → helper.
const directHelperEnv = "E2B_FC_DIRECT_HELPER"

var pinnedMountNS struct {
	once        sync.Once
	path        string
	err         error
	cmd         *exec.Cmd
	keepOpen    *os.File // write end of the pipe, open as long as the orchestrator runs
	prepareVMOK bool     // result of the helper --prepare-vm probe
	directOK    bool     // directHelperEnv is on and the helper -mntns probe passed
	warnOnce    sync.Once
	// holderGone is set as soon as the holder has exited and been reaped.
	// From then on its pid may belong to an unrelated process, so
	// /proc/<pid>/ns/mnt must not be used even if the path exists.
	holderGone atomic.Bool
}

func prepareVMEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(prepareVMEnv))) {
	case "0", "false", "no", "off":
		return false
	}

	return true
}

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

// buildStartCommand builds the Firecracker start command; the returned closeFn
// is called after the command started (it closes the parent's copy of the
// netns fd passed in).
//
// With a usable helper and a sandbox restored from a snapshot (not a template
// build VM) it uses the pinned minimal mount namespace: with prepArgv (V2
// layout) and a passed --prepare-vm probe the whole bash preparation chain
// moves into the helper and the chain is nsenter -> unshare -> helper ->
// firecracker; otherwise it is nsenter -> unshare -> bash -c <script>. Without
// a usable helper, or for other VMs, it falls back to
// `unshare -m -- bash -c <script>` (copying the host mount table).
// With E2B_FC_DIRECT_HELPER and the -mntns probe passing, the helper does the
// nsenter and unshare steps itself on its own locked thread (after
// unshare(CLONE_FS)), saving the start chain two execs: helper -> firecracker.
func buildStartCommand(
	ctx context.Context,
	execCtx context.Context,
	config cfg.BuilderConfig,
	startScript string,
	slot *network.Slot,
	restoredSandbox bool,
	prepArgv []string,
	fcPath string,
) (*exec.Cmd, func()) {
	// The tap keeper may hold a TAP queue for the slot (E2B_TAP_HOLD); only the
	// pinned mount namespace start chain hands it to Firecracker. A Firecracker
	// that ignores FC_TAP_FD opens the tap by name, so the keeper drops the
	// queue first; it is held again when the slot returns to the pool. Without a
	// held queue the Firecracker binary is not read.
	var tapQueue *os.File
	if slot != nil && slot.HoldsTapQueue() {
		if firecrackerTakesTapFD(fcPath) {
			tapQueue = slot.TakeTapQueue()
		} else {
			slot.ReleaseHeldTap(ctx)
			fallback.Note(ctx, "network.tap_hold", "firecracker")
		}
	}
	fallback := func() (*exec.Cmd, func()) {
		// A start that does not hand the taken TAP queue to Firecracker gives it
		// back, so that Firecracker can open this single-queue TAP by name.
		if tapQueue != nil {
			tapQueue.Close()
			slot.ReleaseHeldTap(ctx)
		}

		return exec.CommandContext(execCtx,
			"unshare",
			"-m",
			"--",
			"bash",
			"-c",
			startScript,
		), func() {}
	}

	helper := strings.TrimSpace(config.FirecrackerNetnsExecHelper)
	if helper == "" || helper == "disabled" || helper == "ip-netns-exec" || !restoredSandbox {
		return fallback()
	}

	// The start script runs Firecracker with ip netns exec when the helper is
	// not usable, and that only works outside the pinned mount namespace,
	// which has no /run/netns. Decide both from the same check.
	if !netnsExecHelperUsable(helper) {
		noteStartChain(ctx, "helper_unusable")

		return fallback()
	}

	pinPath, err := pinnedMountNSPath(ctx, helper)
	if err != nil {
		pinnedMountNS.warnOnce.Do(func() {
			zap.L().Warn("pinned mount namespace unavailable, falling back to plain unshare for all sandboxes", zap.Error(err))
		})
		noteStartChain(ctx, "mount_ns_setup")

		return fallback()
	}

	// If the holder died, fall back instead of failing the start. Checking only
	// that /proc/<pid>/ns/mnt exists is not enough: once the holder is reaped
	// its pid can be reused by an unrelated process.
	if pinnedMountNS.holderGone.Load() {
		pinnedMountNS.warnOnce.Do(func() {
			zap.L().Warn("pinned mount namespace holder has exited, falling back to plain unshare for all sandboxes", zap.String("path", pinPath))
		})
		noteStartChain(ctx, "holder_gone")

		return fallback()
	}
	if _, err := os.Stat(pinPath); err != nil {
		pinnedMountNS.warnOnce.Do(func() {
			zap.L().Warn("pinned mount namespace holder is gone, falling back to plain unshare for all sandboxes", zap.String("path", pinPath), zap.Error(err))
		})
		noteStartChain(ctx, "holder_gone")

		return fallback()
	}

	// Open the target netns in the host mount namespace view (/run/netns is not
	// visible in the sandbox's new mount namespace) and pass it to the start
	// chain through ExtraFiles, as fd 3 in the child
	netnsFile, err := os.Open(netnsHostPath(slot))
	if err != nil {
		zap.L().Error("open sandbox netns failed, falling back to plain unshare", zap.String("netns", slot.NamespaceID()), zap.Error(err))
		noteStartChain(ctx, "netns_open")

		return fallback()
	}

	// What the helper binary now at the path supports.
	prepareVMOK, directOK := startHelperCaps(helper, pinPath)
	noteStartChainSteps(ctx, prepArgv, prepareVMOK, directOK)

	// With the slim mount table the holder is already private, so the copied
	// mount namespace is private too; unshare's default --propagation private
	// would change it all again recursively under the global namespace_sem
	// write lock.
	unshare := []string{"unshare", "-m", "--"}
	if slimMountNS {
		unshare = []string{"unshare", "-m", "--propagation", "unchanged", "--"}
	}
	inner := append(slices.Clone(unshare), "bash", "-c", startScript)
	usePrep := len(prepArgv) > 0 && prepareVMOK && prepareVMEnabled()
	if usePrep {
		inner = append(slices.Clone(unshare), prepArgv...)
	}

	var cmd *exec.Cmd
	if usePrep && directOK {
		// prepArgv holds the helper, --prepare-vm and the remaining arguments;
		// -mntns goes right after --prepare-vm.
		cmd = exec.CommandContext(execCtx,
			prepArgv[0], append([]string{prepArgv[1], "-mntns", pinPath}, prepArgv[2:]...)...,
		)
	} else {
		cmd = exec.CommandContext(execCtx,
			"nsenter", append([]string{"--mount=" + pinPath}, inner...)...,
		)
	}
	cmd.ExtraFiles = []*os.File{netnsFile}
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", fcNetnsFDEnv, 3))

	return cmd, extendStartCommand(cmd, netnsFile, tapQueue)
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

// noteStartChain counts a restored sandbox's start that leaves the pinned
// mount namespace chain for plain `unshare -m -- bash -c`, which copies the
// whole host mount table: reason is helper_unusable, mount_ns_setup,
// holder_gone or netns_open. Only the first of these was logged.
func noteStartChain(ctx context.Context, reason string) {
	fallback.Note(ctx, "fc.start_chain", reason)
}

// noteStartChainSteps counts a start through the pinned mount namespace that
// keeps a step the switches ask to leave out: the bash script instead of
// --prepare-vm (fc.prepare_vm), or nsenter and unshare instead of the helper
// entering the namespace itself (fc.direct_helper), because the helper at the
// path did not pass the probe.
func noteStartChainSteps(ctx context.Context, prepArgv []string, prepareVMOK, directOK bool) {
	if len(prepArgv) == 0 || !prepareVMEnabled() {
		return
	}
	if !prepareVMOK {
		fallback.Note(ctx, "fc.prepare_vm", "unsupported")

		return
	}
	if directHelperEnabled() && !directOK {
		fallback.Note(ctx, "fc.direct_helper", "unsupported")
	}
}

// netnsHostPath returns the path of the slot's netns in the host view.
func netnsHostPath(slot *network.Slot) string {
	return filepath.Join("/run/netns", slot.NamespaceID())
}

// WarmupPinnedMountNS creates the pinned minimal mount namespace early at
// startup. Call it after /run/netns is isolated and leftover netns are cleaned
// up, and before the network pool fills, so the holder's frozen mount table is
// minimal and references no netns. If it is unavailable it only logs, and
// sandbox starts fall back to plain unshare -m.
func WarmupPinnedMountNS(ctx context.Context, builderConfig cfg.BuilderConfig) {
	helper := strings.TrimSpace(builderConfig.FirecrackerNetnsExecHelper)
	if helper == "" || helper == "disabled" || helper == "ip-netns-exec" {
		return
	}

	// Probe the helper now rather than in the first sandbox starts.
	if !netnsExecHelperUsable(helper) {
		return
	}
	if _, err := pinnedMountNSPath(ctx, helper); err != nil {
		zap.L().Error("warmup pinned mount namespace failed", zap.Error(err))
	}
}

// pinnedMountNSPath returns the path referencing the pinned minimal mount
// namespace, or an error if it is unavailable.
func pinnedMountNSPath(ctx context.Context, helper string) (string, error) {
	pinnedMountNS.once.Do(func() {
		pinnedMountNS.path, pinnedMountNS.err = setupPinnedMountNS(ctx, helper)
	})

	return pinnedMountNS.path, pinnedMountNS.err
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

func setupPinnedMountNS(ctx context.Context, helper string) (string, error) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("create holder lifetime pipe: %w", err)
	}

	// The holder: private propagation keeps its mount table from growing with
	// the host; it first unmounts /run/netns so it references no netns (the
	// start chain enters the netns by fd and does not need the directory); then
	// it blocks reading stdin and exits on EOF when the orchestrator exits. With
	// the slim mount table it also drops the mounts a sandbox does not need.
	script := holderScriptDefault
	if slimMountNS {
		script = holderScript
	}
	cmd := exec.CommandContext(context.Background(),
		"unshare", "-m", "--propagation", "private", "--",
		"sh", "-c", script,
	)
	cmd.Stdin = pipeR

	if err := cmd.Start(); err != nil {
		pipeR.Close()
		pipeW.Close()

		return "", fmt.Errorf("start mount ns holder: %w", err)
	}
	// The child has its copy of the read end; close the parent's. The write end
	// stays open until the orchestrator exits
	pipeR.Close()

	teardown := func() {
		pipeW.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}

	nsPath := fmt.Sprintf("/proc/%d/ns/mnt", cmd.Process.Pid)

	// Wait until the child has really unshared (its mnt ns inode differs from
	// the host's)
	selfNS, err := os.Stat("/proc/self/ns/mnt")
	if err != nil {
		teardown()

		return "", fmt.Errorf("stat self mount ns: %w", err)
	}
	selfStat := selfNS.Sys().(*syscall.Stat_t)

	deadline := time.Now().Add(5 * time.Second)
	unshared := false
	for time.Now().Before(deadline) {
		if childNS, err := os.Stat(nsPath); err == nil {
			childStat := childNS.Sys().(*syscall.Stat_t)
			if childStat.Ino != selfStat.Ino || childStat.Dev != selfStat.Dev {
				unshared = true

				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !unshared {
		teardown()

		return "", fmt.Errorf("wait for mount ns holder unshare: timeout")
	}

	// Probe 1: can nsenter enter the pinned mount namespace (absolute path, the
	// unix.Exec family does no PATH lookup)
	if out, err := exec.CommandContext(ctx, "nsenter", "--mount="+nsPath, "/bin/true").CombinedOutput(); err != nil {
		teardown()

		return "", fmt.Errorf("nsenter pinned mount ns failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	// Probe 2: does the helper support E2B_FC_NETNS_FD (the helper and the
	// orchestrator may come from different deployments; without support fall
	// back entirely, so the start chain does not rely on a missing capability)
	selfNetNS, err := os.Open("/proc/self/ns/net")
	if err != nil {
		teardown()

		return "", fmt.Errorf("open self netns for helper probe: %w", err)
	}
	probe := exec.CommandContext(ctx, helper, "self", "/bin/true")
	probe.ExtraFiles = []*os.File{selfNetNS}
	probe.Env = append(os.Environ(), fmt.Sprintf("%s=%d", fcNetnsFDEnv, 3))
	out, probeErr := probe.CombinedOutput()
	selfNetNS.Close()
	if probeErr != nil {
		teardown()

		return "", fmt.Errorf("helper %s does not support %s mode: %w (%s)", helper, fcNetnsFDEnv, probeErr, strings.TrimSpace(string(out)))
	}

	// Probe 3: does the helper support --prepare-vm. Not fatal: without it the
	// start falls back to the bash script (exactly the behavior before)
	prepProbe := exec.CommandContext(ctx, helper, "--prepare-vm", "--probe")
	if out, err := prepProbe.CombinedOutput(); err != nil {
		zap.L().Warn("helper does not support --prepare-vm, falling back to bash start script", zap.String("helper", helper), zap.Error(err), zap.String("output", strings.TrimSpace(string(out))))
	} else {
		pinnedMountNS.prepareVMOK = true
		zap.L().Info("helper --prepare-vm probe passed, bash start script chain merged into helper", zap.String("helper", helper))
	}

	// Probe 4: with E2B_FC_DIRECT_HELPER on, whether the helper can enter the
	// pinned mount namespace itself with -mntns.
	if pinnedMountNS.prepareVMOK && prepareVMEnabled() && directHelperEnabled() {
		directProbe := exec.CommandContext(ctx, helper, "--prepare-vm", "-mntns", nsPath, "--probe")
		if out, err := directProbe.CombinedOutput(); err != nil {
			zap.L().Warn("helper cannot enter the pinned mount namespace itself, keeping nsenter and unshare", zap.String("helper", helper), zap.Error(err), zap.String("output", strings.TrimSpace(string(out))))
		} else {
			pinnedMountNS.directOK = true
			zap.L().Info("helper enters the pinned mount namespace itself, nsenter and unshare dropped from the start chain", zap.String("helper", helper))
		}
	}
	// Record what the setup probes found for this helper binary (startHelperCaps).
	recordHelperCaps(helper)

	pinnedMountNS.cmd = cmd
	pinnedMountNS.keepOpen = pipeW

	watchHolder(cmd)
	mountNSHolderStarted.Store(true)

	zap.L().Sugar().Infof("pinned minimal mount namespace via holder pid %d (%s)", cmd.Process.Pid, nsPath)

	return nsPath, nil
}

// watchHolder reaps the holder. It normally exits with the orchestrator; an
// early exit means something killed it. holderGone is set right after the
// reap, before its pid can have been handed out again in practice.
func watchHolder(cmd *exec.Cmd) {
	go func() {
		err := cmd.Wait()
		pinnedMountNS.holderGone.Store(true)
		zap.L().Warn("pinned mount namespace holder exited, sandbox start falls back to plain unshare", zap.Int("pid", cmd.Process.Pid), zap.Error(err))
	}()
}

// mountNSHolderStarted is set once the mount namespace holder is set up.
var mountNSHolderStarted atomic.Bool

// orchestrator.helper.alive reports the helper processes of this package:
// with E2B_FC_SPAWNER on, how many spawners run out of how many there should
// be; once the mount namespace holder is set up, 1 while it runs. The holder
// is not started again: a holder made later would copy the host mounts of
// that moment, such as those of a template build, and keep them alive in its
// private namespace, so their unmount in the host would no longer free them.
// A node whose holder is gone starts every restored sandbox with plain
// unshare (counted as fc.start_chain holder_gone) until it restarts.
var _ = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc").
	Int64ObservableGauge("orchestrator.helper.alive",
		metric.WithDescription("Helper processes that run: helper, and for the spawners also the places"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if fcSpawners > 0 {
				o.Observe(liveSpawners(), metric.WithAttributes(attribute.String("helper", "fc_spawner"), attribute.Int("of", fcSpawners)))
			}
			if mountNSHolderStarted.Load() {
				var alive int64
				if !pinnedMountNS.holderGone.Load() {
					alive = 1
				}
				o.Observe(alive, metric.WithAttributes(attribute.String("helper", "mount_ns_holder")))
			}

			return nil
		})))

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
