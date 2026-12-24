package vmm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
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
//     through ExtraFiles (fd 3 in the child; E2B_VMM_NETNS_FD tells
//     vmm-netns-exec in the script to setns by fd), so the start does not rely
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
// `unshare -m` start and is logged once.

// vmmNetnsFDEnv matches netnsFDEnv in cmd/vmm-netns-exec
const vmmNetnsFDEnv = "E2B_VMM_NETNS_FD"

// helperGoMaxProcsEnv: with a P per host core, vmm-netns-exec's threads wake each other and spin. Firecracker ignores it.
const helperGoMaxProcsEnv = "GOMAXPROCS=1"

// mountPrivateEnv lets vmm-netns-exec --prepare-vm skip mount --make-rprivate /; an older helper ignores it.
const mountPrivateEnv = "E2B_VMM_MOUNT_PRIVATE"

// slimMountNS (E2B_VMM_SLIM_MOUNT_NS) makes the pinned mount namespace cheaper to copy at every start. The switch also
// has the slot firewall open its socket per operation (network/firewall.go).
var slimMountNS = env.SwitchOn("E2B_VMM_SLIM_MOUNT_NS")

// prepareVMEnv controls whether vmm-netns-exec --prepare-vm replaces the bash
// preparation chain (mount, mkdir and ln processes become direct system calls
// in the helper). On by default, 0/false turns it off; a helper that fails the
// probe also falls back to the script.
const prepareVMEnv = "E2B_VMM_PREPARE_VM"

// directHelper (E2B_VMM_DIRECT_HELPER) starts the --prepare-vm helper directly, which enters the pinned namespace (-mntns).
var directHelper = env.SwitchOn("E2B_VMM_DIRECT_HELPER")

var pinnedMountNS struct {
	once        sync.Once
	path        string
	err         error
	cmd         *exec.Cmd
	keepOpen    *os.File // write end of the pipe, open as long as the orchestrator runs
	prepareVMOK bool     // result of the helper --prepare-vm probe
	directOK    bool     // directHelper is on and the helper -mntns probe passed
	warnOnce    sync.Once
	// holderGone is set as soon as the holder has exited and been reaped.
	// From then on its pid may belong to an unrelated process, so
	// /proc/<pid>/ns/mnt must not be used even if the path exists.
	holderGone atomic.Bool
}

func prepareVMEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(env.SwitchValue(prepareVMEnv))) {
	case "0", "false", "no", "off":
		return false
	}

	return true
}

var (
	// usableNetnsExecHelpers caches by path whether the helper runs; WarmupPinnedMountNS probes it at startup.
	usableNetnsExecHelpers sync.Map
	// probeNetnsExecHelperMu makes the starts that come together wait for one probe of a helper.
	probeNetnsExecHelperMu sync.Mutex
)

const netnsExecHelperProbeTimeout = 5 * time.Second

// NetnsExecHelperUsable reports whether the helper runs; if not, every start would fail, so ip netns exec is used.
func NetnsExecHelperUsable(path string) bool {
	if usable, ok := usableNetnsExecHelpers.Load(path); ok {
		return usable.(bool)
	}
	probeNetnsExecHelperMu.Lock()
	defer probeNetnsExecHelperMu.Unlock()
	if usable, ok := usableNetnsExecHelpers.Load(path); ok {
		return usable.(bool)
	}
	// LookPath also resolves a bare name in PATH, as the start script's shell does.
	resolved, err := exec.LookPath(path)
	if err == nil {
		err = probeNetnsExecHelper(resolved)
	}
	if err != nil {
		zap.L().Warn("netns exec helper is not usable, falling back to the shell launcher",
			zap.String("path", path), zap.Error(err))
	}
	usableNetnsExecHelpers.Store(path, err == nil)

	return err == nil
}

// probeNetnsExecHelper runs the helper without arguments, which must exit 2 with its usage.
func probeNetnsExecHelper(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), netnsExecHelperProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
	cmd.Env = append(os.Environ(), helperGoMaxProcsEnv)
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr) && exitErr.ExitCode() == 2:
		return nil
	case err == nil:
		return errors.New("exited 0 without arguments, expected the usage exit 2")
	default:
		return err
	}
}

// DirectPrepareReady reports whether BuildStartCommand will exec the helper
// directly without an nsenter/unshare wrapper, so the spawned child PID becomes
// the VMM process itself and can safely inherit a held TAP fd.
func DirectPrepareReady(ctx context.Context, helper string) bool {
	helper = strings.TrimSpace(helper)
	if helper == "" || helper == "disabled" || helper == "ip-netns-exec" {
		return false
	}
	if !NetnsExecHelperUsable(helper) || !prepareVMEnabled() {
		return false
	}
	if _, err := pinnedMountNSPath(ctx, helper); err != nil {
		return false
	}

	return pinnedMountNS.prepareVMOK &&
		pinnedMountNS.directOK &&
		!pinnedMountNS.holderGone.Load()
}

// StartCommandOptions describes a VMM launch wrapped by BuildStartCommand.
type StartCommandOptions struct {
	MetricPrefix     string
	Helper           string
	StartScript      string
	PrepareArgv      []string
	RestoredSandbox  bool
	Slot             *network.Slot
	TapQueue         *os.File
	TapEnv           []string
	TapRequireDirect bool
}

// BuildStartCommand builds the VMM start command. The returned cleanup func
// closes parent-side copies of passed FDs (netns and optional TAP queue) and
// should be called once the command has started or been abandoned.
//
// For restored sandboxes with a usable helper, it launches inside the pinned
// minimal mount namespace (using --prepare-vm directly or via nsenter, or
// running StartScript inside nsenter). Otherwise it falls back to plain
// `unshare -m -- bash -c <StartScript>`.
func BuildStartCommand(
	ctx context.Context,
	execCtx context.Context,
	opts StartCommandOptions,
) (*exec.Cmd, func()) {
	fallback := func() (*exec.Cmd, func()) {
		// Only the pinned chain hands the taken queue over; give it back for an open by name.
		if opts.TapQueue != nil {
			opts.TapQueue.Close()
			if opts.Slot != nil {
				opts.Slot.ReleaseHeldTap(ctx)
			}
		}

		return exec.CommandContext(execCtx,
			"unshare",
			"-m",
			"--",
			"bash",
			"-c",
			opts.StartScript,
		), func() {}
	}

	if !opts.RestoredSandbox {
		return fallback()
	}

	helper := strings.TrimSpace(opts.Helper)
	if helper == "" || helper == "disabled" || helper == "ip-netns-exec" {
		return fallback()
	}

	// Without a usable helper the script runs ip netns exec, which needs the /run/netns the pinned namespace lacks.
	if !NetnsExecHelperUsable(helper) {
		noteStartChain(ctx, opts.MetricPrefix, "helper_unusable")

		return fallback()
	}
	pinPath, err := pinnedMountNSPath(ctx, helper)
	if err != nil {
		pinnedMountNS.warnOnce.Do(func() {
			zap.L().Warn("pinned mount namespace unavailable, falling back to plain unshare for all sandboxes", zap.Error(err))
		})
		noteStartChain(ctx, opts.MetricPrefix, "mount_ns_setup")

		return fallback()
	}

	// If the holder died, fall back instead of failing the start. Checking only
	// that /proc/<pid>/ns/mnt exists is not enough: once the holder is reaped
	// its pid can be reused by an unrelated process.
	if pinnedMountNS.holderGone.Load() {
		pinnedMountNS.warnOnce.Do(func() {
			zap.L().Warn("pinned mount namespace holder has exited, falling back to plain unshare for all sandboxes", zap.String("path", pinPath))
		})
		noteStartChain(ctx, opts.MetricPrefix, "holder_gone")

		return fallback()
	}
	if _, err := os.Stat(pinPath); err != nil {
		pinnedMountNS.warnOnce.Do(func() {
			zap.L().Warn("pinned mount namespace holder is gone, falling back to plain unshare for all sandboxes", zap.String("path", pinPath), zap.Error(err))
		})
		noteStartChain(ctx, opts.MetricPrefix, "holder_gone")

		return fallback()
	}

	usePrep := len(opts.PrepareArgv) > 0 && pinnedMountNS.prepareVMOK && prepareVMEnabled()
	useDirect := usePrep && pinnedMountNS.directOK
	if opts.TapQueue != nil && opts.TapRequireDirect && !useDirect {
		// PrepareArgv was rendered for a pre-opened TAP fd that only direct exec can safely inherit.
		noteStartChainSteps(ctx, opts.MetricPrefix, opts.PrepareArgv)

		return fallback()
	}

	// Open the target netns in the host mount namespace view (/run/netns is not
	// visible in the sandbox's new mount namespace) and pass it to the start
	// chain through ExtraFiles, as fd 3 in the child
	netnsFile, err := os.Open(opts.Slot.NamespacePath())
	if err != nil {
		zap.L().Error("open sandbox netns failed, falling back to plain unshare", zap.String("netns", opts.Slot.NamespaceID()), zap.Error(err))
		noteStartChain(ctx, opts.MetricPrefix, "netns_open")

		return fallback()
	}

	noteStartChainSteps(ctx, opts.MetricPrefix, opts.PrepareArgv)
	// The slim holder and its copy are private already; unshare's default would walk the table again under namespace_sem.
	unshare := []string{"unshare", "-m", "--"}
	if slimMountNS {
		unshare = []string{"unshare", "-m", "--propagation", "unchanged", "--"}
	}
	inner := append(slices.Clone(unshare), "bash", "-c", opts.StartScript)
	if usePrep {
		inner = append(slices.Clone(unshare), opts.PrepareArgv...)
	}

	var cmd *exec.Cmd
	if useDirect {
		// PrepareArgv is the helper, --prepare-vm and the rest; -mntns goes right after --prepare-vm.
		cmd = exec.CommandContext(execCtx,
			opts.PrepareArgv[0], append([]string{opts.PrepareArgv[1], "-mntns", pinPath}, opts.PrepareArgv[2:]...)...,
		)
	} else {
		cmd = exec.CommandContext(execCtx,
			"nsenter", append([]string{"--mount=" + pinPath}, inner...)...,
		)
	}
	cmd.ExtraFiles = []*os.File{netnsFile}
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", vmmNetnsFDEnv, 3))

	return cmd, extendStartCommand(cmd, netnsFile, opts.TapQueue, opts.TapEnv)
}

// extendStartCommand adds the helper's env and an optional tap queue at fd 4 (the helper closes only fd 3); its close runs once.
func extendStartCommand(cmd *exec.Cmd, netnsFile, tapQueue *os.File, tapEnv []string) func() {
	cmd.Env = append(cmd.Env, helperGoMaxProcsEnv)
	if slimMountNS {
		cmd.Env = append(cmd.Env, mountPrivateEnv+"=1")
	}
	if tapQueue == nil {
		return sync.OnceFunc(func() { netnsFile.Close() })
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, tapQueue)
	cmd.Env = append(cmd.Env, tapEnv...)

	return sync.OnceFunc(func() {
		netnsFile.Close()
		tapQueue.Close()
	})
}

// PrepareVM holds the mounts and symlinks needed by the native VMM launcher.
type PrepareVM struct {
	SandboxDir   string
	RootfsSource string
	RootfsName   string
	KernelSource string
	KernelDir    string
	KernelName   string
}

func (p PrepareVM) Argv(helper, namespace string, vmmArgv ...string) []string {
	argv := []string{
		strings.TrimSpace(helper), "--prepare-vm",
		"-sandbox-dir", p.SandboxDir,
		"-rootfs-src", p.RootfsSource,
		"-rootfs-name", p.RootfsName,
		"-kernel-src", p.KernelSource,
		"-kernel-dir", p.KernelDir,
		"-kernel-name", p.KernelName,
		namespace,
	}

	return append(argv, vmmArgv...)
}

func startChainMetricPrefix(prefix string) string {
	if prefix == "" {
		return "fc"
	}

	return prefix
}

func noteStartChain(ctx context.Context, prefix, reason string) {
	fallback.Note(ctx, startChainMetricPrefix(prefix)+".start_chain", reason)
}

// noteStartChainSteps counts a pinned start that keeps a step the switches leave out, the helper having failed its probe.
func noteStartChainSteps(ctx context.Context, prefix string, prepArgv []string) {
	if len(prepArgv) == 0 || !prepareVMEnabled() {
		return
	}
	p := startChainMetricPrefix(prefix)
	if !pinnedMountNS.prepareVMOK {
		fallback.Note(ctx, p+".prepare_vm", "unsupported")

		return
	}
	if directHelper && !pinnedMountNS.directOK {
		fallback.Note(ctx, p+".direct_helper", "unsupported")
	}
}

// WarmupPinnedMountNS creates the pinned minimal mount namespace early at
// startup. Call it after /run/netns is isolated and leftover netns are cleaned
// up, and before the network pool fills, so the holder's frozen mount table is
// minimal and references no netns. If it is unavailable it only logs, and
// sandbox starts fall back to plain unshare -m.
func WarmupPinnedMountNS(ctx context.Context, builderConfig cfg.BuilderConfig) {
	helper := strings.TrimSpace(builderConfig.VMMNetnsExecHelper)
	if helper == "" || helper == "disabled" || helper == "ip-netns-exec" {
		return
	}

	// Probe the helper now rather than in the first sandbox starts.
	if !NetnsExecHelperUsable(helper) {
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

// holderScript also unmounts the system mounts Firecracker never uses: every start copies the table under the global
// namespace_sem, and the helper's Go runtime reading mountinfo makes a cgroup path per mount under css_set_lock. The
// mounts of the containers and pods running at startup go too: the holder does not see them unmounted on the host, so it
// would keep a deleted pod's volume in use for as long as the orchestrator runs.
const holderScript = `umount -l /run/netns 2>/dev/null
awk '$5 ~ "^/(var/lib/(docker|containerd|containers|kubelet)|run/(docker|containerd|containers))/|/overlay2/[^/]+/merged$|/alloc/[^/]+/[^/]+/(secrets|private)$|^/sys/fs/cgroup(/|$)|^/sys/kernel/(debug|tracing|security|config)(/|$)|^/sys/fs/(bpf|selinux|fuse)(/|$)|^/sys/firmware/|^/proc/sys/fs/binfmt_misc$|^/boot(/|$)" {print $5}' /proc/self/mountinfo | sort -r | while read -r m; do umount -l "$m" 2>/dev/null; done
read _ || true`

func setupPinnedMountNS(ctx context.Context, helper string) (string, error) {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("create holder lifetime pipe: %w", err)
	}

	// The holder: private propagation keeps its mount table from growing with
	// the host; it first unmounts /run/netns so it references no netns (the
	// start chain enters the netns by fd and does not need the directory); then
	// it blocks reading stdin and exits on EOF when the orchestrator exits
	script := "umount -l /run/netns 2>/dev/null; read _ || true"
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

	// Probe 2: does the helper support E2B_VMM_NETNS_FD (the helper and the
	// orchestrator may come from different deployments; without support fall
	// back entirely, so the start chain does not rely on a missing capability)
	selfNetNS, err := os.Open("/proc/self/ns/net")
	if err != nil {
		teardown()

		return "", fmt.Errorf("open self netns for helper probe: %w", err)
	}
	probe := exec.CommandContext(ctx, helper, "self", "/bin/true")
	probe.ExtraFiles = []*os.File{selfNetNS}
	probe.Env = append(os.Environ(), fmt.Sprintf("%s=%d", vmmNetnsFDEnv, 3))
	out, probeErr := probe.CombinedOutput()
	selfNetNS.Close()
	if probeErr != nil {
		teardown()

		return "", fmt.Errorf("helper %s does not support %s mode: %w (%s)", helper, vmmNetnsFDEnv, probeErr, strings.TrimSpace(string(out)))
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

	// Probe 4: can the helper enter the pinned mount namespace itself (-mntns, E2B_VMM_DIRECT_HELPER)
	if pinnedMountNS.prepareVMOK && prepareVMEnabled() && directHelper {
		directProbe := exec.CommandContext(ctx, helper, "--prepare-vm", "-mntns", nsPath, "--probe")
		if out, err := directProbe.CombinedOutput(); err != nil {
			zap.L().Warn("helper cannot enter the pinned mount namespace itself, keeping nsenter and unshare", zap.String("helper", helper), zap.Error(err), zap.String("output", strings.TrimSpace(string(out))))
		} else {
			pinnedMountNS.directOK = true
			zap.L().Info("helper enters the pinned mount namespace itself, nsenter and unshare dropped from the start chain", zap.String("helper", helper))
		}
	}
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

var mountNSHolderStarted atomic.Bool

// MountNSHolderStatus reports whether the shared holder was started and is still alive.
func MountNSHolderStatus() (started, alive bool) {
	return mountNSHolderStarted.Load(), !pinnedMountNS.holderGone.Load()
}
