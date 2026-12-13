//go:build linux

package fc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapio"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/cgroup"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/socket"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/template"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/fc/client/operations"
	"github.com/e2b-dev/infra/packages/shared/pkg/keys"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	sbxlogger "github.com/e2b-dev/infra/packages/shared/pkg/logger/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

var tracer = otel.Tracer("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc")

// fcSetpgid (E2B_FC_SETPGID=1) starts Firecracker in a process group of its own instead of a session of its own, unless
// the orchestrator has a controlling terminal or a session would decide how Firecracker is scheduled. setsid() also
// builds a scheduler autogroup whatever kernel.sched_autogroup_enabled says, which walks the runqueue of every possible
// CPU (0.6 to 1 ms with 384 CPUs) on the path of every start and resume. Without a terminal the new session adds
// nothing: Firecracker still leads a group whose id is its pid, so signals to the orchestrator's group stay away from it
// and the startup reclaim still kills it by group. With a terminal it keeps a session of its own, so it never shares
// that terminal; where the autogroup schedules it (see sessionSchedules), it keeps one so that each VM keeps its own
// share of the CPU.
var fcSetpgid = os.Getenv("E2B_FC_SETPGID") == "1"

// sessionSchedules reports whether a session of its own changes how Firecracker is scheduled: the kernel schedules a
// task by the autogroup of its session only while kernel.sched_autogroup_enabled is 1 and the task is in the root cpu
// cgroup. Firecracker starts in the orchestrator's cgroup, so this process's cgroup is the one that counts.
var sessionSchedules = sync.OnceValue(func() bool {
	return autogroupOn(readTrimmed("/proc/sys/kernel/sched_autogroup_enabled")) &&
		rootCPUCgroup(readTrimmed("/proc/self/cgroup"), func(p string) string {
			return readTrimmed(path.Join("/sys/fs/cgroup", p, "cgroup.controllers"))
		})
})

func readTrimmed(name string) string {
	b, err := os.ReadFile(name)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(b))
}

// autogroupOn reads kernel.sched_autogroup_enabled; a kernel without the sysctl has no autogroup.
func autogroupOn(sysctl string) bool {
	return sysctl == "1"
}

// rootCPUCgroup reports whether the task whose /proc/<pid>/cgroup is procCgroup is scheduled in the root cpu cgroup.
// cgroup v1: the hierarchy that carries the cpu controller places it at "/". cgroup v2: no cgroup on its path below
// the root has the cpu controller (controllersOf returns the cgroup.controllers of a path). Anything that cannot be
// read counts as the root, which keeps the session.
func rootCPUCgroup(procCgroup string, controllersOf func(path string) string) bool {
	unified, haveUnified := "", false
	for _, line := range strings.Split(procCgroup, "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(fields) != 3 {
			continue
		}
		if fields[1] == "" {
			unified, haveUnified = fields[2], true

			continue
		}
		if slices.Contains(strings.Split(fields[1], ","), "cpu") {
			return fields[2] == "/"
		}
	}
	if !haveUnified {
		return true
	}
	for p := path.Clean("/" + unified); p != "/"; p = path.Dir(p) {
		if slices.Contains(strings.Fields(controllersOf(p)), "cpu") {
			return false
		}
	}

	return true
}

// noControllingTerminal reports whether this process has no controlling terminal: opening /dev/tty fails then.
var noControllingTerminal = sync.OnceValue(func() bool {
	f, err := os.OpenFile("/dev/tty", os.O_RDONLY|syscall.O_NOCTTY, 0)
	if err != nil {
		return true
	}
	f.Close()

	return false
})

// fcSysProcAttr is how a Firecracker process detaches from the orchestrator: a new process group, or a new session.
func fcSysProcAttr() *syscall.SysProcAttr {
	if fcSetpgid && noControllingTerminal() && !sessionSchedules() {
		return &syscall.SysProcAttr{Setpgid: true}
	}

	return &syscall.SysProcAttr{Setsid: true} // Create a new session
}

// fcLogFilter wraps an io.Writer and suppresses Firecracker FlushMetrics
// request/response log line pairs that fire every few seconds and create
// excessive noise. The stateful flag is safe because Firecracker's API server
// is single-threaded: request and response logs are always adjacent with no
// interleaving from other actions.
type fcLogFilter struct {
	w            io.Writer
	skipResponse atomic.Bool
}

func (f *fcLogFilter) Write(p []byte) (n int, err error) {
	var filtered []byte

	for _, line := range bytes.SplitAfter(p, []byte("\n")) {
		if len(line) == 0 {
			continue
		}

		if bytes.Contains(line, []byte("FlushMetrics")) {
			f.skipResponse.Store(true)

			continue
		}

		if f.skipResponse.Load() && bytes.Contains(line, []byte("The request was executed successfully")) {
			f.skipResponse.Store(false)

			continue
		}

		filtered = append(filtered, line...)
	}

	if len(filtered) > 0 {
		_, err = f.w.Write(filtered)
	}

	return len(p), err
}

// ext4RootFlags are the ext4 mount flags passed on the kernel cmdline.
// discard: ext4 issues TRIM on freed blocks so they are elided from the
// snapshot diff. It must never include "noload": a filesystem-only snapshot
// resume cold-boots from the snapshot rootfs and relies on ext4 replaying the
// journal on mount.
// noinit_itable: the template's unused inode tables already read as zeros, but ext4lazyinit would write zero pages over
// them in every sandbox (the drive rejects WRITE_ZEROES), which a later pause has to flush.
const ext4RootFlags = "discard,noinit_itable"

type ProcessOptions = vmm.ProcessOptions

type TokenBucketConfig = vmm.TokenBucketConfig

type RateLimiterConfig = vmm.RateLimiterConfig

type Process struct {
	ordinarySnapshotEpoch atomic.Uint64
	Versions              Config

	cmd     *exec.Cmd
	execCtx context.Context
	// spawned is set when the fc spawner started cmd (see spawner.go)
	spawned *spawnedCmd

	// closeNetnsFD closes the parent's copy of the netns fd passed to the start
	// chain through ExtraFiles, after the command started; a no-op without one
	closeNetnsFD func()

	config                cfg.BuilderConfig
	firecrackerSocketPath string
	metricsPath           string

	slot           *network.Slot
	rootfsProvider rootfs.Provider
	rootfsPath     string
	kernelPath     string
	files          *storage.SandboxFiles

	exit *utils.ErrorOnce

	// startExit is set before Exit when the process exits by itself during start; startDone once the start has ended.
	startExit   atomic.Pointer[StartExitError]
	startDone   atomic.Bool
	startOutput outputTail

	client *apiClient

	// memMappings caches the process's guest-memory layout for
	// NewGuestMemWriter: Firecracker maps guest memory at boot and never
	// remaps it while the process lives, so the first answer stays the
	// answer and rollback need not spend a round trip re-asking for it.
	memMappingsMu sync.Mutex
	memMappings   []GuestRegionUffdMapping

	// balloonAccum is the cumulative virtio-balloon snapshot summed by the
	// metrics-reader goroutine (FC's SharedIncMetric resets per flush).
	balloonAccum atomic.Pointer[BalloonMetricsSnapshot]
}

func NewProcess(
	ctx context.Context,
	execCtx context.Context,
	config cfg.BuilderConfig,
	slot *network.Slot,
	files *storage.SandboxFiles,
	versions Config,
	rootfsProvider rootfs.Provider,
	rootfsPaths RootfsPaths,
) (*Process, error) {
	ctx, childSpan := tracer.Start(ctx, "initialize-fc", trace.WithAttributes(
		attribute.Int("sandbox.slot.index", slot.Idx),
	))
	defer childSpan.End()

	// Build the firecracker start script and get computed paths
	tScript := time.Now()
	startBuilder := NewStartScriptBuilder(config)
	startScript, err := startBuilder.Build(versions, files, rootfsPaths, slot.NamespaceID())
	if err != nil {
		return nil, err
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] fc.NewProcess build start-script cost: %.3f ms, kernel=%s, rootfs=%s",
		time.Since(tScript).Seconds()*1000, startScript.KernelPath, startScript.RootfsPath)

	telemetry.SetAttributes(ctx,
		attribute.String("sandbox.cmd", startScript.Value),
	)

	tStatFc := time.Now()
	_, err = os.Stat(versions.FirecrackerPath(config))
	if err != nil {
		return nil, fmt.Errorf("error stating firecracker binary: %w", err)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] fc.NewProcess stat firecracker binary cost: %.3f ms, path=%s",
		time.Since(tStatFc).Seconds()*1000, versions.FirecrackerPath(config))

	tStatKernel := time.Now()
	_, err = os.Stat(versions.HostKernelPath(config))
	if err != nil {
		return nil, fmt.Errorf("error stating kernel file: %w", err)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] fc.NewProcess stat kernel file cost: %.3f ms, path=%s",
		time.Since(tStatKernel).Seconds()*1000, versions.HostKernelPath(config))

	tCmd := time.Now()
	restoredSandbox := rootfsPaths.TemplateID != "" && rootfsPaths.BuildID != ""

	// A restored V2 sandbox may use the vmm-netns-exec --prepare-vm chain
	// (buildStartCommand checks the helper probe and E2B_VMM_PREPARE_VM);
	// otherwise nil keeps the bash script
	var prepArgv []string
	if restoredSandbox && rootfsPaths.TemplateVersion >= 2 {
		prepArgv = startBuilder.PrepareVMArgv(versions, files, rootfsPaths, slot.NamespaceID())
	}

	cmd, closeNetnsFD := buildStartCommand(ctx, execCtx, config, startScript.Value, slot, restoredSandbox, prepArgv, versions.FirecrackerPath(config))
	fcClient := newApiClient(files.SandboxFirecrackerSocketPath())
	fcClient.trackDirtyPages = TrackDirtyPagesEnabled(versions.FirecrackerPath(config))

	p := &Process{
		Versions:              versions,
		exit:                  utils.NewErrorOnce(),
		cmd:                   cmd,
		execCtx:               execCtx,
		closeNetnsFD:          closeNetnsFD,
		firecrackerSocketPath: files.SandboxFirecrackerSocketPath(),
		metricsPath:           files.SandboxMetricsFifoPath(),
		config:                config,
		client:                fcClient,
		rootfsProvider:        rootfsProvider,
		files:                 files,
		slot:                  slot,

		kernelPath: startScript.KernelPath,
		rootfsPath: startScript.RootfsPath,
	}

	cmd.SysProcAttr = fcSysProcAttr()
	zap.L().Sugar().Debugf("[ResumeSandbox] fc.NewProcess build exec.Cmd cost: %.3f ms",
		time.Since(tCmd).Seconds()*1000)

	return p, nil
}

func (p *Process) configure(
	ctx context.Context,
	sbxMetadata sbxlogger.LoggerMetadata,
	stdoutExternal io.Writer,
	stderrExternal io.Writer,
	cgroupFD int,
) error {
	ctx, childSpan := tracer.Start(ctx, "configure-fc")
	defer childSpan.End()

	tIoWriter := time.Now()
	stdoutWriter := &zapio.Writer{Log: sbxlogger.I(sbxMetadata).Logger.Detach(ctx), Level: zap.InfoLevel}
	stdoutWriters := []io.Writer{stdoutWriter, &p.startOutput}
	if stdoutExternal != nil {
		stdoutWriters = append(stdoutWriters, stdoutExternal)
	}
	p.cmd.Stdout = &fcLogFilter{w: io.MultiWriter(stdoutWriters...)}

	stderrWriter := &zapio.Writer{Log: sbxlogger.I(sbxMetadata).Logger.Detach(ctx), Level: zap.ErrorLevel}
	stderrWriters := []io.Writer{stderrWriter, &p.startOutput}
	if stderrExternal != nil {
		stderrWriters = append(stderrWriters, stderrExternal)
	}
	p.cmd.Stderr = io.MultiWriter(stderrWriters...)
	zap.L().Sugar().Debugf("[ResumeSandbox] fc.configure setup io-writers cost: %.3f ms",
		time.Since(tIoWriter).Seconds()*1000)

	// Set up cgroup FD for atomic placement via CLONE_INTO_CGROUP.
	// The cgroup is created and owned by the caller (Sandbox); Process only
	// uses the FD during clone.
	if cgroupFD != cgroup.NoCgroupFD {
		p.cmd.SysProcAttr.UseCgroupFD = true
		p.cmd.SysProcAttr.CgroupFD = cgroupFD
	}

	// Create the metrics FIFO before Firecracker starts.
	// Firecracker will open the write end once PUT /metrics is called.
	if err := syscall.Mkfifo(p.metricsPath, 0o600); err != nil {
		return fmt.Errorf("error creating fc metrics FIFO: %w", err)
	}

	tStart := time.Now()
	err := p.startCmd(ctx)
	// ExtraFiles were duplicated into the child at fork; the parent's copy can
	// be closed once the start returned
	p.closeNetnsFD()
	if err != nil {
		// cmd.Process is nil when Start fails, so Stop() won't reach the FIFO cleanup.
		// Remove the FIFO here to avoid leaving it behind.
		_ = os.Remove(p.metricsPath)

		return fmt.Errorf("error starting fc process: %w", err)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] fc.configure cmd.Start cost: %.3f ms, pid=%d",
		time.Since(tStart).Seconds()*1000, p.osProcess().Pid)
	// startCtx ignores the caller's deadline (the socket wait has its own bound) but ends on a cancel or the exit.
	startCtx, cancelStart := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancelStart(errors.New("fc finished starting"))
	stopForward := context.AfterFunc(ctx, func() {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			cancelStart(context.Cause(ctx))
		}
	})
	defer stopForward()

	go func() {
		defer stderrWriter.Close()
		defer stdoutWriter.Close()

		if exitNetpoll {
			awaitExitNetpoll(p.osProcess().Pid)
		}
		waitErr := p.waitCmd()
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				// Check if the process was killed by a signal
				if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() && (status.Signal() == syscall.SIGKILL || status.Signal() == syscall.SIGTERM) {
					p.exit.SetError(nil)
					cancelStart(fmt.Errorf("fc process was killed: %w", waitErr))

					return
				}
			}

			logger.L().Error(ctx, "error waiting for fc process", zap.Error(waitErr))

			errMsg := fmt.Errorf("error waiting for fc process: %w", waitErr)
			cause := p.recordStartExit(waitErr, errMsg)
			p.exit.SetError(errMsg)

			cancelStart(cause)

			return
		}

		cause := p.recordStartExit(nil, errors.New("fc process exited"))
		p.exit.SetError(nil)
		cancelStart(cause)
	}()

	// Wait for the FC process to start so we can use FC API
	tSocket := time.Now()
	err = socket.Wait(startCtx, p.firecrackerSocketPath)
	if err == nil {
		err = waitSocketAccepting(startCtx, p.firecrackerSocketPath)
	}
	if err != nil {
		errMsg := fmt.Errorf("error waiting for fc socket: %w", err)

		fcStopErr := p.Stop(ctx)

		return errors.Join(errMsg, fcStopErr)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] fc.configure wait fc-socket cost: %.3f ms, socket=%s",
		time.Since(tSocket).Seconds()*1000, p.firecrackerSocketPath)

	return nil
}

const (
	acceptTimeout       = 10 * time.Second
	acceptRetryInterval = time.Millisecond
)

// waitSocketAccepting returns once the socket at path accepts connections, which Firecracker refuses until it listens.
func waitSocketAccepting(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, acceptTimeout)
	defer cancel()
	var d net.Dialer
	for {
		conn, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			return conn.Close()
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("dial fc api socket: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("fc api socket does not accept connections: %w", context.Cause(ctx))
		case <-time.After(acceptRetryInterval):
		}
	}
}

// exitNetpoll (E2B_FC_EXIT_NETPOLL) parks the exit waiter in the network poller instead of a blocking waitid.
var exitNetpoll = os.Getenv("E2B_FC_EXIT_NETPOLL") == "1"

// awaitExitNetpoll returns once the child pid has exited, leaving it unreaped, or at once if its pidfd cannot be polled.
func awaitExitNetpoll(pid int) {
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		fallback.Note(nil, "fc.exit_netpoll", fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return
	}
	// A non-blocking descriptor makes os.NewFile register it with the poller.
	f := os.NewFile(uintptr(fd), "fc-pidfd")
	defer f.Close()
	rc, err := f.SyscallConn()
	if err != nil {
		fallback.Note(nil, "fc.exit_netpoll", "poller") //nolint:staticcheck // no ctx here

		return
	}
	// Read parks while the function reports false, until the pidfd turns readable at the exit.
	_ = rc.Read(func(fd uintptr) bool {
		return pidfdExited(int(fd))
	})
}

// pidfdExited reports whether the process behind pidfd has exited, without reaping or blocking. EINTR is retried,
// since the edge-triggered poller would not report the exit again; any other error leaves it to the blocking wait.
func pidfdExited(pidfd int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PIDFD, pidfd, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return true
		}

		// With WNOHANG and nothing to report the kernel leaves info zeroed.
		return info.Signo != 0
	}
}

func (p *Process) Create(
	ctx context.Context,
	sbxMetadata sbxlogger.LoggerMetadata,
	vCPUCount int64,
	memoryMB int64,
	hugePages bool,
	freePageReporting bool,
	freePageHinting bool,
	options ProcessOptions,
	txRateLimit RateLimiterConfig,
	driveRateLimit RateLimiterConfig,
	cgroupFD int,
) (e error) {
	ctx, childSpan := tracer.Start(ctx, "create-fc")
	defer childSpan.End()
	defer func() { e = p.finishStart(e, false) }() // the VM runs only once startVM succeeds

	// Symlink /dev/null to the rootfs link path, so we can start the FC process without the rootfs and then symlink the real rootfs.
	err := utils.SymlinkForce("/dev/null", p.files.SandboxCacheRootfsLinkPath(p.config.StorageConfig))
	if err != nil {
		return fmt.Errorf("error symlinking rootfs: %w", err)
	}

	err = p.configure(
		ctx,
		sbxMetadata,
		options.Stdout,
		options.Stderr,
		cgroupFD,
	)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error starting fc process: %w", err), fcStopErr)
	}

	// Start the metrics reader goroutine before calling setMetrics.
	// The goroutine blocks on open(O_RDONLY) until Firecracker opens the write end,
	// which happens when it processes PUT /metrics below.
	p.startMetricsReader(ctx)

	err = p.client.setMetrics(ctx, p.metricsPath)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting fc metrics: %w", err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "set fc metrics")

	// IPv4 configuration - format: [local_ip]::[gateway_ip]:[netmask]:hostname:iface:dhcp_option:[dns]
	ipv4 := fmt.Sprintf("%s::%s:%s:instance:%s:off:%s", p.slot.NamespaceIP(), p.slot.TapIPString(), p.slot.TapMaskString(), p.slot.VpeerName(), p.slot.TapName())
	kernelArgs := buildKernelArgs(ipv4, options).String()
	err = p.client.setBootSource(ctx, kernelArgs, p.kernelPath)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting fc boot source %q): %w", p.kernelPath, err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "set fc boot source config")

	// Rootfs
	rootfsPath, err := p.rootfsProvider.Path()
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error getting rootfs path: %w", err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "got rootfs path")

	err = utils.SymlinkForce(rootfsPath, p.files.SandboxCacheRootfsLinkPath(p.config.StorageConfig))
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error symlinking rootfs: %w", err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "symlinked rootfs")

	err = p.client.setRootfsDrive(ctx, p.rootfsPath, options.IoEngine, buildRateLimiter(driveRateLimit))
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting fc drivers config: %w", err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "set fc drivers config")

	err = p.client.setNetworkInterface(ctx, p.slot.VpeerName(), p.slot.TapName(), p.slot.TapMAC(), buildRateLimiter(txRateLimit))
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting fc network config: %w", err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "set fc network config")

	err = p.client.setMachineConfig(ctx, vCPUCount, memoryMB, hugePages)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting fc machine config: %w", err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "set fc machine config")

	err = p.client.setEntropyDevice(ctx)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting fc entropy config: %w", err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "set fc entropy config")

	if freePageReporting || freePageHinting {
		if err := p.client.installBalloon(ctx, freePageReporting, freePageHinting); err != nil {
			fcStopErr := p.Stop(ctx)

			return errors.Join(fmt.Errorf("error installing balloon device: %w", err), fcStopErr)
		}
		telemetry.ReportEvent(ctx, "installed balloon device",
			attribute.Bool("balloon.free_page_reporting", freePageReporting),
			attribute.Bool("balloon.free_page_hinting", freePageHinting),
		)
	}

	// Write MMDS metadata before boot when an access token is provided (the
	// cold-boot/reboot user path) so the guest envd can authenticate /init the
	// same way it does after a memory resume. The MMDS transport is already
	// configured by setNetworkInterface above. Template-build cold boots leave
	// AccessToken nil and skip this, preserving their existing behavior.
	if options.AccessToken != nil {
		md := sbxMetadata.LoggerMetadata()
		meta := &MmdsMetadata{
			SandboxID:            md.SandboxID,
			TemplateID:           md.TemplateID,
			LogsCollectorAddress: fmt.Sprintf("http://%s/logs", p.config.NetworkConfig.OrchestratorInSandboxIPAddress),
			AccessTokenHash:      keys.HashAccessToken(*options.AccessToken),
		}
		if err := p.client.setMmds(ctx, meta); err != nil {
			fcStopErr := p.Stop(ctx)

			return errors.Join(fmt.Errorf("error setting mmds: %w", err), fcStopErr)
		}
		telemetry.ReportEvent(ctx, "set fc mmds metadata")
	}

	err = p.client.startVM(ctx)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error starting fc: %w", err), fcStopErr)
	}

	telemetry.ReportEvent(ctx, "started fc")

	return nil
}

// ResumeInPlace resumes the already-running Firecracker process after an
// in-place snapshot (Pause + CreateSnapshot). Unlike Resume it does not
// reconfigure FC, wait for a UFFD socket or load a snapshot — the process,
// memory and rootfs overlay are all still live; it only un-pauses the VM.
func (p *Process) ResumeInPlace(
	ctx context.Context,
) error {
	ctx, span := tracer.Start(ctx, "resume-fc-in-place")
	defer span.End()

	if err := p.client.resumeVM(ctx); err != nil {
		return fmt.Errorf("could not resume sandbox: %w", err)
	}

	return nil
}

func (p *Process) Resume(
	ctx context.Context,
	sbxMetadata sbxlogger.SandboxMetadata,
	uffdSocketPath string,
	snapfile template.File,
	uffdReady chan struct{},
	accessToken *string,
	cgroupFD int,
	useMemfd bool,
	useSyncWP bool,
	txRateLimit RateLimiterConfig,
	driveRateLimit RateLimiterConfig,
) (e error) {
	ctx, span := tracer.Start(ctx, "resume-fc")
	defer span.End()
	traceID := span.SpanContext().TraceID().String()
	vmRunning, leaveGate := false, func() {}
	defer func() { e = p.endResume(e, vmRunning, leaveGate) }()

	// Symlink /dev/null to the rootfs link path, so we can start the FC process without the rootfs and then symlink the real rootfs.
	tSymlink := time.Now()
	rootfsLinkPath := p.files.SandboxCacheRootfsLinkPath(p.config.StorageConfig)
	err := utils.SymlinkForce("/dev/null", rootfsLinkPath)
	if err != nil {
		return fmt.Errorf("error symlinking rootfs: %w", err)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] fc.Resume symlink /dev/null cost: %.3f ms, link=%s, traceID=%s",
		time.Since(tSymlink).Seconds()*1000, rootfsLinkPath, traceID)

	// create errgroup with context that handled socket wait + rootfs symlink
	eg, egCtx := errgroup.WithContext(ctx)

	eg.Go(func() error {
		err := p.configure(
			egCtx,
			sbxMetadata,
			nil,
			nil,
			cgroupFD,
		)
		if err != nil {
			return fmt.Errorf("error starting fc process: %w", err)
		}

		telemetry.ReportEvent(egCtx, "configured fc")

		return nil
	})

	eg.Go(func() error {
		phaseStart := time.Now()
		ctx, uffdSpan := tracer.Start(egCtx, "wait-uffd-socket")
		err := socket.Wait(ctx, uffdSocketPath)
		uffdSpan.End()

		if err != nil {
			return fmt.Errorf("error waiting for uffd socket: %w", err)
		}

		telemetry.ReportEvent(egCtx, "uffd socket ready")
		zap.L().Sugar().Debugf("[ResumeSandbox] wait uffd-socket-ready cost: %.3f ms, uffd=%s, traceID=%s",
			time.Since(phaseStart).Seconds()*1000, uffdSocketPath, traceID)

		return nil
	})

	eg.Go(func() error {
		phaseStart := time.Now()
		_, rootfsSpan := tracer.Start(egCtx, "wait-rootfs-path")
		rootfsPath, err := p.rootfsProvider.Path()
		rootfsSpan.End()

		if err != nil {
			return fmt.Errorf("error getting rootfs path: %w", err)
		}
		zap.L().Sugar().Debugf("[ResumeSandbox] get rootfs-provider path cost: %.3f ms, path=%s, traceID=%s",
			time.Since(phaseStart).Seconds()*1000, rootfsPath, traceID)

		tSymlink2 := time.Now()
		err = utils.SymlinkForce(rootfsPath, rootfsLinkPath)
		if err != nil {
			return fmt.Errorf("error symlinking rootfs: %w", err)
		}

		telemetry.ReportEvent(egCtx, "symlinked rootfs")
		zap.L().Sugar().Debugf("[ResumeSandbox] symlink real-rootfs cost: %.3f ms, src=%s, dst=%s, traceID=%s",
			time.Since(tSymlink2).Seconds()*1000, rootfsPath, rootfsLinkPath, traceID)

		return nil
	})

	tEgWait := time.Now()
	err = eg.Wait()
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error waiting for uffd socket or symlinking rootfs: %w", err), fcStopErr)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] eg.Wait (configure+uffd-socket+rootfs-symlink) total cost: %.3f ms, traceID=%s",
		time.Since(tEgWait).Seconds()*1000, traceID)

	// Start the metrics reader goroutine before calling setMetrics (same ordering as Create).
	p.startMetricsReader(ctx)

	err = p.client.setMetrics(ctx, p.metricsPath)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting fc metrics: %w", err), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "set fc metrics")

	if gate := RestoreGateFrom(ctx); gate != nil {
		leaveGate = gate.Leave
	}
	phase5Start := time.Now()
	err = p.client.loadSnapshot(
		ctx,
		uffdSocketPath,
		uffdReady,
		snapfile,
		useMemfd,
		useSyncWP,
	)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error loading snapshot: %w", err), fcStopErr)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] load snapshot cost: %.3f ms, snapfile=%s, traceID=%s",
		time.Since(phase5Start).Seconds()*1000, snapfile.Path(), traceID)

	// Always apply/reset rate limits before resuming so any limits
	// persisted in the snapshot are overwritten by the current config.
	if setErr := p.client.setTxRateLimit(ctx, p.slot.VpeerName(), txRateLimit); setErr != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting TX rate limit: %w", setErr), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "configured tx rate limit")

	if setErr := p.client.setDriveRateLimit(ctx, rootfsDriveID, driveRateLimit); setErr != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting drive rate limit: %w", setErr), fcStopErr)
	}
	telemetry.ReportEvent(ctx, "configured drive rate limit")

	phase6Start := time.Now()
	err = p.client.resumeVM(ctx)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error resuming vm: %w", err), fcStopErr)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] resumeVM (FC API) cost: %.3f ms, traceID=%s",
		time.Since(phase6Start).Seconds()*1000, traceID)
	vmRunning = true

	phase7Start := time.Now()
	meta := &MmdsMetadata{
		SandboxID:            sbxMetadata.SandboxID,
		TemplateID:           sbxMetadata.TemplateID,
		LogsCollectorAddress: fmt.Sprintf("http://%s/logs", p.config.NetworkConfig.OrchestratorInSandboxIPAddress),
	}

	tHash := time.Now()
	if accessToken != nil && *accessToken != "" {
		meta.AccessTokenHash = keys.HashAccessToken(*accessToken)
	} else {
		meta.AccessTokenHash = keys.HashAccessToken("")
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] hash access token cost: %.3f ms, traceID=%s",
		time.Since(tHash).Seconds()*1000, traceID)

	err = p.client.setMmds(ctx, meta)
	if err != nil {
		fcStopErr := p.Stop(ctx)

		return errors.Join(fmt.Errorf("error setting mmds: %w", err), fcStopErr)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] setMmds (FC API) cost: %.3f ms, traceID=%s",
		time.Since(phase7Start).Seconds()*1000, traceID)

	telemetry.SetAttributes(
		ctx,
		attribute.String("sandbox.cmd.dir", p.cmd.Dir),
		attribute.String("sandbox.cmd.path", p.cmd.Path),
	)

	return nil
}

// Exit exposes the process exit signal for the VMM backend contract.
func (p *Process) Exit() *utils.ErrorOnce {
	return p.exit
}

// RestoreGate is a starting slot held across Process.Resume, which leaves it unless a StartExitError keeps it for the
// retry of the start; whoever puts a gate into the context leaves it in the end too, so Leave is idempotent.
type RestoreGate interface {
	Leave()
}

type restoreGateKey struct{}

// WithRestoreGate returns a context whose Process.Resume calls go through gate.
func WithRestoreGate(ctx context.Context, gate RestoreGate) context.Context {
	return context.WithValue(ctx, restoreGateKey{}, gate)
}

// RestoreGateFrom returns the gate WithRestoreGate put into ctx, or nil.
func RestoreGateFrom(ctx context.Context) RestoreGate {
	gate, _ := ctx.Value(restoreGateKey{}).(RestoreGate)

	return gate
}

// endResume ends Resume (see finishStart), leaving the restore gate unless a StartExitError keeps it for the retry.
func (p *Process) endResume(err error, vmRunning bool, leaveGate func()) error {
	err = p.finishStart(err, vmRunning)
	var startExit *StartExitError
	if !errors.As(err, &startExit) {
		leaveGate()
	}

	return err
}

func (p *Process) Pid() (int, error) {
	proc := p.osProcess()
	if proc == nil {
		return 0, errors.New("fc process not started")
	}

	return proc.Pid, nil
}

func (p *Process) Stop(ctx context.Context) error {
	proc := p.osProcess()
	if proc == nil {
		// No cmd.Wait records the exit of a process that never ran: a stop waiting for Exit would wait forever.
		err := errors.New("fc process not started")
		p.exit.SetError(err)

		return err
	}

	// Always remove the metrics FIFO, even if the process already exited,
	// to avoid leaving orphaned files behind.
	if removeErr := os.Remove(p.metricsPath); removeErr != nil && !os.IsNotExist(removeErr) {
		logger.L().Warn(ctx, "failed to remove fc metrics FIFO", zap.Error(removeErr), logger.WithSandboxID(p.files.SandboxID))
	}

	pid := proc.Pid

	// Check if the Firecracker leader has already exited. Descendant cleanup is
	// handled by the sandbox cgroup so Stop never signals a numeric process group.
	select {
	case <-p.Exit().Done():
		logger.L().Info(ctx, "fc process already exited", logger.WithSandboxID(p.files.SandboxID))

		return nil
	default:
	}

	// this function should never fail b/c a previous context was canceled.
	ctx = context.WithoutCancel(ctx)

	// On Linux >= 5.4, Go backs os.Process with pidfd, so Signal is safe against PID reuse.
	err := proc.Signal(syscall.SIGTERM)
	if err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			// Reaped, but Exit may not be set yet: wait for it below.
			logger.L().Info(ctx, "fc process already exited", logger.WithSandboxID(p.files.SandboxID))
		} else {
			logger.L().Warn(ctx, "failed to send SIGTERM to fc process", zap.Error(err), logger.WithSandboxID(p.files.SandboxID))
		}
	}

	termDeadline := time.NewTimer(10 * time.Second)
	defer termDeadline.Stop()

	select {
	case <-p.Exit().Done():
		return nil
	case <-termDeadline.C:
		killErr := proc.Kill()
		if killErr == nil {
			logger.L().Info(ctx, "sent SIGKILL to fc process because it was not responding to SIGTERM for 10 seconds",
				logger.WithSandboxID(p.files.SandboxID),
			)
		}
		if errors.Is(killErr, os.ErrProcessDone) {
			logger.L().Info(ctx, "fc process already exited", logger.WithSandboxID(p.files.SandboxID))

			return nil
		}
		if killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
			logger.L().Warn(ctx, "failed to send SIGKILL to fc process", zap.Error(killErr), logger.WithSandboxID(p.files.SandboxID))
		}

		killDeadline := time.NewTimer(time.Second)
		defer killDeadline.Stop()

		select {
		case <-p.Exit().Done():
			return nil
		case <-killDeadline.C:
			return fmt.Errorf("fc process %d still exists after SIGKILL", pid)
		}
	}
}

// StopNoWait sends SIGTERM and returns Stop as the wait for the exit, or nil after a Stop with nothing to wait for.
func (p *Process) StopNoWait(ctx context.Context) (func() error, error) {
	proc := p.osProcess()
	select {
	case <-p.Exit().Done():
		proc = nil
	default:
	}
	if proc == nil {
		return nil, p.Stop(ctx)
	}
	_ = proc.Signal(syscall.SIGTERM) // Stop sends it again and logs a failure

	return func() error { return p.Stop(context.WithoutCancel(ctx)) }, nil
}

func (p *Process) Pause(ctx context.Context) error {
	ctx, childSpan := tracer.Start(ctx, "pause-fc")
	defer childSpan.End()

	return p.client.pauseVM(ctx)
}

// freePageHintDone is FC's FREE_PAGE_HINT_DONE: the host_cmd value FC writes
// back after the guest's FREE_PAGE_HINT_STOP when start used acknowledge_on_stop.
const freePageHintDone int64 = 1

// BalloonFreePageReporting reports whether this VM's balloon device runs
// continuous free-page reporting. Boot-time device truth straight from FC:
// a resumed sandbox's Config does not carry it (the device travels with the
// snapshot). False when no balloon is installed.
func (p *Process) BalloonFreePageReporting(ctx context.Context) (bool, error) {
	return p.client.balloonFreePageReporting(ctx)
}

// PauseFreePageReporting defers all balloon free-page-reporting discards
// until ResumeFreePageReporting; see the client method for semantics.
// Requires an FC build with the /balloon/reporting endpoints.
func (p *Process) PauseFreePageReporting(ctx context.Context) error {
	return p.client.pauseFreePageReporting(ctx)
}

// FreePageReportingPaused reports whether the balloon's free-page reporting
// is currently paused (positive confirmation for the CoW window's
// no-discard precondition).
func (p *Process) FreePageReportingPaused(ctx context.Context) (bool, error) {
	return p.client.freePageReportingPaused(ctx)
}

// ResumeFreePageReporting re-enables free-page-reporting discards and
// processes anything deferred while paused. Idempotent.
func (p *Process) ResumeFreePageReporting(ctx context.Context) error {
	return p.client.resumeFreePageReporting(ctx)
}

// DrainBalloon triggers a free-page-hinting run and blocks until the cycle
// completes or ctx fires. No-op on FC < v1.14 and when no balloon is configured.
func (p *Process) DrainBalloon(ctx context.Context) error {
	ctx, span := tracer.Start(ctx, "drain-balloon")
	outcome := "ok"
	defer func() {
		span.SetAttributes(attribute.String("drain-balloon.outcome", outcome))
		span.End()
	}()

	if !FCSupportsFreePageHinting(p.Versions.FirecrackerVersion) {
		outcome = "fc-unsupported"

		return nil
	}

	if err := p.client.startBalloonHinting(ctx, true); err != nil {
		var notConfigured *operations.StartBalloonHintingBadRequest
		if errors.As(err, &notConfigured) {
			outcome = "not-configured"

			return nil
		}

		outcome = "start-failed"

		return fmt.Errorf("start balloon hinting: %w", err)
	}

	if err := pollFphDone(ctx, p.client.describeBalloonHinting); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			outcome = "timeout"
		} else {
			outcome = "describe-failed"
		}

		return err
	}

	return nil
}

func pollFphDone(ctx context.Context, describe func(ctx context.Context) (int64, error)) error {
	backoff := 5 * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}

		host, err := describe(ctx)
		if err != nil {
			return fmt.Errorf("balloon hinting status: %w", err)
		}
		if host == freePageHintDone {
			return nil
		}
		backoff = min(backoff*2, 50*time.Millisecond)
	}
}

// ResumeVM resumes a VM paused for a local checkpoint.
func (p *Process) ResumeVM(ctx context.Context) error { return p.client.resumeVM(ctx) }

// CreateSnapshot VM needs to be paused before creating a snapshot.
// Memory is not written by Firecracker here — it is read out of the process
// separately (see ExportMemory), which is the e2b direct-mem behaviour.
func (p *Process) CreateSnapshot(ctx context.Context, snapfilePath string) error {
	ctx, childSpan := tracer.Start(ctx, "create-snapshot-fc")
	defer childSpan.End()

	err := p.client.createSnapshot(ctx, snapfilePath, "", "", false)
	if err == nil {
		p.ordinarySnapshotEpoch.Add(1)
	}
	return err
}

// CreateSnapshotWithMemFile VM needs to be paused before creating a snapshot.
//
// Unlike CreateSnapshot, this lets Firecracker write the guest memory itself
// into memFilePath. With diff set, only pages dirtied since the previous
// snapshot are written, at their original offsets, leaving the rest of the
// file as holes — dirty page tracking must have been armed at boot/load time.
func (p *Process) CreateSnapshotWithMemFile(ctx context.Context, snapfilePath string, memFilePath string, dirtyBitmapPath string, diff bool) error {
	ctx, childSpan := tracer.Start(ctx, "create-snapshot-with-mem-file-fc")
	defer childSpan.End()

	return p.client.createSnapshot(ctx, snapfilePath, memFilePath, dirtyBitmapPath, diff)
}

// TrackDirtyPages reports whether this VM was started with dirty page tracking armed, which a diff snapshot needs.
func (p *Process) TrackDirtyPages() bool {
	return p.client != nil && p.client.trackDirtyPages
}

// RollbackSnapshot rewinds the paused VM to a snapshot in place, keeping this
// process. Only the forked Firecracker knows the endpoint; an unmodified one
// yields RollbackUnsupportedError and the restore fails — there is no
// rebuild route.
func (p *Process) RollbackSnapshot(ctx context.Context, snapfilePath string, memFilePath string, revertBitmapPath string) (*RollbackResult, error) {
	ctx, childSpan := tracer.Start(ctx, "rollback-snapshot-fc")
	defer childSpan.End()

	return p.client.rollbackSnapshot(ctx, p.firecrackerSocketPath, snapfilePath, memFilePath, revertBitmapPath)
}

// SaveDirtyBitmap has the forked Firecracker write the live dirty bitmap —
// the pages dirtied since the last snapshot or rollback — to path in the
// FCDB sidecar format. The VM must be paused. The export does not disturb
// dirty tracking: the set stays visible to the next snapshot or rollback.
func (p *Process) SaveDirtyBitmap(ctx context.Context, path string) error {
	ctx, childSpan := tracer.Start(ctx, "save-dirty-bitmap-fc")
	defer childSpan.End()

	return p.client.saveDirtyBitmap(ctx, p.firecrackerSocketPath, path)
}

// OrdinarySnapshotEpoch changes when an upstream snapshot resets FC's dirty
// bitmap. The local incremental chain must be rebased before it is used again.
func (p *Process) OrdinarySnapshotEpoch() uint64 { return p.ordinarySnapshotEpoch.Load() }
