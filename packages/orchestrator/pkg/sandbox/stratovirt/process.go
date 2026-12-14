package stratovirt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapio"
	"golang.org/x/sync/errgroup"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/socket"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/template"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/env"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	sbxlogger "github.com/e2b-dev/infra/packages/shared/pkg/logger/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

var tracer = otel.Tracer("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/stratovirt")

const (
	windowsUEFIFirmwareFile      = "QEMU_EFI-pflash.raw"
	androidBootloaderFile        = "bootloader.stratovirt"
	stratoVirtLogLevelEnv        = "STRATOVIRT_LOG_LEVEL"
	stratoVirtRestoreLogLevel    = "error"
	stratoVirtConsoleMinLogLevel = "info"
)

var _ vmm.Process = (*Process)(nil)

var androidDiskNames = []string{storage.RootfsName, storage.PersistentName, storage.SDCardName}

type Process struct {
	ordinarySnapshotEpoch atomic.Uint64

	// Resume 启动命令所需的资源规格，Create 时记录；恢复路径由 SetResumeResources 设置。
	vcpuCount int64
	memoryMB  int64
	hugePages bool
	Versions  Config

	cmd       *exec.Cmd
	spawned   *vmm.SpawnedCmd
	qmpSocket string
	qmpClient *qmpClient

	config          cfg.BuilderConfig
	slot            *network.Slot
	rootfsProviders []rootfs.Provider
	rootfsPaths     vmm.RootfsPaths
	rootfsPath      string
	kernelPath      string
	files           *storage.SandboxFiles
	vsockGuestCID   int64

	exitOnce *utils.ErrorOnce
	execCtx  context.Context
}

func (p *Process) prepareDiskLinks() error {
	for i, provider := range p.rootfsProviders {
		name := storage.RootfsName
		if i < len(androidDiskNames) {
			name = androidDiskNames[i]
		}
		link := p.files.SandboxCacheDiskLinkPath(p.config.StorageConfig, name)
		if err := utils.SymlinkForce("/dev/null", link); err != nil {
			return fmt.Errorf("initialize %s disk link: %w", name, err)
		}
		path, err := provider.Path()
		if err != nil {
			return fmt.Errorf("get %s disk path: %w", name, err)
		}
		if err := utils.SymlinkForce(path, link); err != nil {
			return fmt.Errorf("symlink %s disk: %w", name, err)
		}
	}
	return nil
}

func (p *Process) SetVsockConfig(cid int64) {
	p.vsockGuestCID = cid
}

func NewProcess(
	ctx context.Context,
	execCtx context.Context,
	config cfg.BuilderConfig,
	slot *network.Slot,
	files *storage.SandboxFiles,
	versions Config,
	rootfsProviders []rootfs.Provider,
	rootfsPaths vmm.RootfsPaths,
) (*Process, error) {
	ctx, childSpan := tracer.Start(ctx, "initialize-stratovirt", trace.WithAttributes(
		attribute.Int("sandbox.slot.index", slot.Idx),
	))
	defer childSpan.End()

	_, err := os.Stat(versions.StratoVirtPath(config))
	if err != nil {
		return nil, fmt.Errorf("error stating stratovirt binary: %w", err)
	}

	if versions.OsType.OrDefault() == vmm.OsWindows {
		_, err := os.Stat(filepath.Join(config.FirmwarePackagesRoot, windowsUEFIFirmwareFile))
		if err != nil {
			return nil, fmt.Errorf("error stating UEFI firmware: %w", err)
		}
	} else if versions.OsType.OrDefault() == vmm.OsAndroid {
		androidBootloaderPath := filepath.Join(config.FirmwareDirForVersion(string(versions.AndroidVersion)), androidBootloaderFile)
		if _, err := os.Stat(androidBootloaderPath); err != nil {
			return nil, fmt.Errorf("error stating Android bootloader %q: %w", androidBootloaderPath, err)
		}
	} else if versions.OsType.OrDefault() == vmm.OsLinux {
		_, err := os.Stat(versions.HostKernelPath(config))
		if err != nil {
			return nil, fmt.Errorf("error stating kernel file: %w", err)
		}
	}

	return &Process{
		Versions:        versions,
		exitOnce:        utils.NewErrorOnce(),
		execCtx:         execCtx,
		config:          config,
		qmpSocket:       files.SandboxFirecrackerSocketPath(),
		qmpClient:       newQMPClient(files.SandboxFirecrackerSocketPath()),
		rootfsProviders: rootfsProviders,
		rootfsPaths:     rootfsPaths,
		files:           files,
		slot:            slot,
	}, nil
}

func (p *Process) Create(
	ctx context.Context,
	metadata sbxlogger.LoggerMetadata,
	vcpuCount int64,
	memoryMB int64,
	hugePages bool,
	_ bool,
	_ bool,
	options vmm.ProcessOptions,
	_ vmm.RateLimiterConfig,
	_ vmm.RateLimiterConfig,
	cgroupFD int,
) error {
	p.vcpuCount = vcpuCount
	p.memoryMB = memoryMB
	p.hugePages = hugePages
	ctx, childSpan := tracer.Start(ctx, "create-stratovirt")
	defer childSpan.End()

	err := p.prepareDiskLinks()
	if err != nil {
		return err
	}
	telemetry.ReportEvent(ctx, "got rootfs path")
	telemetry.ReportEvent(ctx, "symlinked rootfs")

	ipv4 := fmt.Sprintf("%s::%s:%s:instance:%s:off:%s",
		p.slot.NamespaceIP(), p.slot.TapIPString(), p.slot.TapMaskString(),
		p.slot.VpeerName(), p.slot.TapName())

	args := defaultKernelArgs(options.InitScriptPath, ipv4, options)
	logLinuxConsole := p.Versions.OsType.OrDefault() == vmm.OsLinux && (options.KernelLogs || options.SystemdToKernelLogs)

	kernelArgsStr := args.String()

	builder := NewCommandBuilder(p.config)
	cmdResult := builder.Build(
		p.Versions,
		p.files,
		p.slot,
		kernelArgsStr,
		env.IsDebug() || logLinuxConsole,
		memoryMB,
		vcpuCount,
		hugePages,
		"",
		p.vsockGuestCID,
		0,
	)

	p.rootfsPath = cmdResult.RootfsPath
	p.kernelPath = cmdResult.KernelPath

	cmd := exec.CommandContext(p.execCtx, "unshare", "-m", "--", "bash", "-c", cmdResult.Value)
	if logLinuxConsole {
		applyStratoVirtLogLevel(cmd, true, env.IsDebug())
	}
	// Cold boot opens the TAP by name. A reused slot may still have an open
	// queue in the TAP keeper when E2B_PAUSE_DEFER_FC_EXIT is enabled.
	if p.slot != nil {
		p.slot.ReleaseHeldTap(ctx)
	}
	sysProcAttr := &syscall.SysProcAttr{Setsid: true}
	if cgroupFD >= 0 {
		sysProcAttr.UseCgroupFD = true
		sysProcAttr.CgroupFD = cgroupFD
	}
	cmd.SysProcAttr = sysProcAttr

	err = p.startProcess(ctx, metadata, options.Stdout, options.Stderr, cmd)
	if err != nil {
		stopErr := p.Stop(ctx)
		return errors.Join(fmt.Errorf("error starting stratovirt process: %w", err), stopErr)
	}

	telemetry.ReportEvent(ctx, "started stratovirt")

	if err := p.setMmdsConfig(ctx); err != nil {
		_ = p.Stop(ctx)
		return fmt.Errorf("set mmds config: %w", err)
	}

	// Linux template builds leave AccessToken nil and skip MMDS (matching Firecracker) so guest envd does not bake the build sandbox ID into snapshots; reboots (AccessToken != nil) and non-Linux guests still write MMDS.
	if p.Versions.OsType.OrDefault() != vmm.OsLinux || options.AccessToken != nil {
		if err := p.setMmds(ctx, metadata.LoggerMetadata(), options.AccessToken); err != nil {
			_ = p.Stop(ctx)
			return fmt.Errorf("set mmds: %w", err)
		}
	}

	return nil
}

func (p *Process) Resume(
	ctx context.Context,
	metadata sbxlogger.SandboxMetadata,
	uffdSocketPath string,
	snapfile template.File,
	uffdReady chan struct{},
	accessToken *string,
	cgroupFD int,
	_ bool,
	_ bool,
	_ vmm.RateLimiterConfig,
	_ vmm.RateLimiterConfig,
) error {
	ctx, span := tracer.Start(ctx, "resume-stratovirt")
	defer span.End()
	traceID := span.SpanContext().TraceID().String()

	restoreDir := p.files.SandboxRestoreDir(p.config.StorageConfig)
	if err := os.MkdirAll(restoreDir, 0o755); err != nil {
		return fmt.Errorf("create restore dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(restoreDir) }
	defer cleanup()

	prepStart := time.Now()
	eg, egCtx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		t0 := time.Now()
		if err := p.prepareDiskLinks(); err != nil {
			return err
		}
		telemetry.ReportEvent(egCtx, "symlinked rootfs")
		zap.L().Sugar().Debugf("[ResumeSandbox] get rootfs path cost: %.3f ms, traceID=%s", time.Since(t0).Seconds()*1000, traceID)

		return nil
	})
	eg.Go(func() error {
		t0 := time.Now()
		if err := restoreSnapshotFiles(snapfile, restoreDir); err != nil {
			return fmt.Errorf("unpack stratovirt snapshot: %w", err)
		}
		telemetry.ReportEvent(egCtx, "unpacked stratovirt snapshot")
		zap.L().Sugar().Debugf("[ResumeSandbox] unpack snapshot cost: %.3f ms, traceID=%s", time.Since(t0).Seconds()*1000, traceID)

		return nil
	})
	eg.Go(func() error {
		t0 := time.Now()
		if err := socket.Wait(egCtx, uffdSocketPath); err != nil {
			return fmt.Errorf("error waiting for uffd socket: %w", err)
		}
		telemetry.ReportEvent(egCtx, "uffd socket ready")
		zap.L().Sugar().Debugf("[ResumeSandbox] get uffd sock path cost: %.3f ms, traceID=%s", time.Since(t0).Seconds()*1000, traceID)

		return nil
	})
	if err := eg.Wait(); err != nil {
		return err
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] sv restore prep total cost: %.3f ms, traceID=%s", time.Since(prepStart).Seconds()*1000, traceID)

	var phaseStart time.Time

	incomingURI := fmt.Sprintf("file:%s,memory=external,mapped=false,uffd_sock=%s", restoreDir, uffdSocketPath)

	// Linux single-NIC restores can inherit a held TAP queue (fd 4) when the
	// helper runs directly (unix.Exec into StratoVirt), so the child PID is
	// StratoVirt itself and StopNoWait's exit gate guarantees fd 4 is closed
	// before slot reuse. Non-direct paths and non-Linux VMs open the TAP by name.
	var tapQueue *os.File
	tapFD := 0
	linuxRestore := p.Versions.OsType.OrDefault() == vmm.OsLinux
	if p.slot != nil && p.slot.HoldsTapQueue() {
		if linuxRestore && vmm.DirectPrepareReady(ctx, p.config.VMMNetnsExecHelper) {
			if tapQueue = p.slot.TakeTapQueue(); tapQueue != nil {
				tapFD = 4
			}
		} else {
			p.slot.ReleaseHeldTap(ctx)
		}
	}

	cmdResult := NewCommandBuilder(p.config).Build(
		p.Versions,
		p.files,
		p.slot,
		"",
		env.IsDebug(),
		p.memoryMB,
		p.vcpuCount,
		p.hugePages,
		incomingURI,
		p.vsockGuestCID,
		tapFD,
	)

	cmd, closeStartFiles := vmm.BuildStartCommand(ctx, p.execCtx, vmm.StartCommandOptions{
		MetricPrefix:     "sv",
		Helper:           p.config.VMMNetnsExecHelper,
		StartScript:      cmdResult.Value,
		PrepareArgv:      cmdResult.PrepareArgv,
		RestoredSandbox:  linuxRestore,
		Slot:             p.slot,
		TapQueue:         tapQueue,
		TapRequireDirect: true,
	})
	defer closeStartFiles()
	applyStratoVirtLogLevel(cmd, false, env.IsDebug())
	sysProcAttr := &syscall.SysProcAttr{Setsid: true}
	if cgroupFD >= 0 {
		sysProcAttr.UseCgroupFD = true
		sysProcAttr.CgroupFD = cgroupFD
	}
	cmd.SysProcAttr = sysProcAttr

	phaseStart = time.Now()
	startErr := p.startProcess(ctx, metadata.LoggerMetadata(), nil, nil, cmd)
	if closeStartFiles != nil {
		closeStartFiles()
	}
	if startErr != nil {
		_ = p.Stop(ctx)
		return fmt.Errorf("error starting stratovirt: %w", startErr)
	}
	telemetry.ReportEvent(ctx, "configured stratovirt")
	zap.L().Sugar().Debugf("[ResumeSandbox] start sv cost: %.3f ms, traceID=%s", time.Since(phaseStart).Seconds()*1000, traceID)

	phaseStart = time.Now()
	select {
	case <-ctx.Done():
		_ = p.Stop(ctx)
		return fmt.Errorf("context canceled while waiting for uffd ready: %w", ctx.Err())
	case <-uffdReady:
	}
	telemetry.ReportEvent(ctx, "uffd ready")
	zap.L().Sugar().Debugf("[ResumeSandbox] sv wait uffd-ready cost: %.3f ms, traceID=%s", time.Since(phaseStart).Seconds()*1000, traceID)

	phaseStart = time.Now()
	if err := p.setMmdsConfig(ctx); err != nil {
		_ = p.Stop(ctx)
		return fmt.Errorf("set mmds config: %w", err)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] sv set mmds-config cost: %.3f ms, traceID=%s", time.Since(phaseStart).Seconds()*1000, traceID)

	phaseStart = time.Now()
	if err := p.setMmds(ctx, metadata.LoggerMetadata(), accessToken); err != nil {
		_ = p.Stop(ctx)
		return fmt.Errorf("set mmds: %w", err)
	}
	zap.L().Sugar().Debugf("[ResumeSandbox] sv set mmds-data cost: %.3f ms, traceID=%s", time.Since(phaseStart).Seconds()*1000, traceID)

	if gate := vmm.RestoreGateFrom(ctx); gate != nil {
		gate.Leave()
	}

	telemetry.ReportEvent(ctx, "resumed stratovirt")
	return nil
}

func (p *Process) startProcess(
	ctx context.Context,
	sbxMetadata sbxlogger.LoggerMetadata,
	stdoutExternal io.Writer,
	stderrExternal io.Writer,
	cmd *exec.Cmd,
) error {
	ctx, childSpan := tracer.Start(ctx, "start-stratovirt-process")
	defer childSpan.End()

	stdoutWriter := &zapio.Writer{Log: sbxlogger.I(sbxMetadata).Logger.Detach(ctx), Level: zap.InfoLevel}
	stdoutWriters := []io.Writer{stdoutWriter}
	if stdoutExternal != nil {
		stdoutWriters = append(stdoutWriters, stdoutExternal)
	}
	cmd.Stdout = io.MultiWriter(stdoutWriters...)

	stderrWriter := &zapio.Writer{Log: sbxlogger.I(sbxMetadata).Logger.Detach(ctx), Level: zap.ErrorLevel}
	stderrWriters := []io.Writer{stderrWriter}
	if stderrExternal != nil {
		stderrWriters = append(stderrWriters, stderrExternal)
	}
	cmd.Stderr = io.MultiWriter(stderrWriters...)

	p.cmd = cmd

	sp, err := vmm.StartCmd(ctx, p.execCtx, cmd)
	if err != nil {
		return fmt.Errorf("error starting stratovirt process: %w", err)
	}
	p.spawned = sp

	startCtx, cancelStart := context.WithCancelCause(ctx)
	defer cancelStart(fmt.Errorf("stratovirt finished starting"))

	go func() {
		defer stderrWriter.Close()
		defer stdoutWriter.Close()

		vmm.AwaitExitIfNetpoll(p.osProcess().Pid)
		waitErr := p.waitCmd()
		p.qmpClient.close()
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() &&
					(status.Signal() == syscall.SIGKILL || status.Signal() == syscall.SIGTERM) {
					p.exitOnce.SetError(nil)
					cancelStart(fmt.Errorf("stratovirt process was killed: %w", waitErr))
					return
				}
			}

			logger.L().Error(ctx, "error waiting for stratovirt process", zap.Error(waitErr))
			errMsg := fmt.Errorf("error waiting for stratovirt process: %w", waitErr)
			p.exitOnce.SetError(errMsg)
			cancelStart(errMsg)
			return
		}

		p.exitOnce.SetError(nil)
		cancelStart(errors.New("stratovirt process exited"))
	}()

	err = socket.Wait(startCtx, p.qmpSocket)
	if err != nil {
		return fmt.Errorf("error waiting for stratovirt QMP socket: %w", err)
	}

	err = p.qmpClient.connect(startCtx)
	if err != nil {
		return fmt.Errorf("error connecting to QMP: %w", err)
	}

	err = p.qmpClient.negotiateCapabilities(ctx)
	if err != nil {
		return fmt.Errorf("error negotiating QMP capabilities: %w", err)
	}

	telemetry.ReportEvent(ctx, "QMP connected and negotiated")

	return nil
}

func (p *Process) Stop(ctx context.Context) error {
	proc := p.osProcess()
	if proc == nil {
		return fmt.Errorf("stratovirt process not started")
	}

	select {
	case <-p.exitOnce.Done():
		logger.L().Info(ctx, "stratovirt process already exited", logger.WithSandboxID(p.files.SandboxID))
		return nil
	default:
	}

	ctx = context.WithoutCancel(ctx)

	state, err := vmm.ProcessState(ctx, proc.Pid)
	if err != nil {
		logger.L().Warn(ctx, "failed to get stratovirt process state", zap.Error(err), logger.WithSandboxID(p.files.SandboxID))
	} else if state == "D" {
		logger.L().Info(ctx, "stratovirt process is in the D state before we call SIGTERM", logger.WithSandboxID(p.files.SandboxID))
	}

	err = p.qmpClient.quitVM(ctx)
	if err != nil {
		logger.L().Warn(ctx, "QMP quit failed, falling back to SIGTERM", zap.Error(err))

		err = proc.Signal(syscall.SIGTERM)
		if errors.Is(err, os.ErrProcessDone) {
			logger.L().Info(ctx, "stratovirt process already exited", logger.WithSandboxID(p.files.SandboxID))

			return nil
		}
		if err != nil {
			logger.L().Warn(ctx, "failed to send SIGTERM to stratovirt process", zap.Error(err))
		}
	}

	go func() {
		select {
		case <-time.After(10 * time.Second):
			err := proc.Kill()
			if err != nil {
				logger.L().Warn(ctx, "failed to send SIGKILL to stratovirt process", zap.Error(err))
			} else {
				logger.L().Info(ctx, "sent SIGKILL to stratovirt process because it was not responding to SIGTERM for 10 seconds", logger.WithSandboxID(p.files.SandboxID))
			}

			state, err := vmm.ProcessState(ctx, proc.Pid)
			if err != nil {
				logger.L().Warn(ctx, "failed to get stratovirt process state after sending SIGKILL", zap.Error(err), logger.WithSandboxID(p.files.SandboxID))
			} else if state == "D" {
				logger.L().Info(ctx, "stratovirt process is in the D state after we call SIGKILL", logger.WithSandboxID(p.files.SandboxID))
			}
		case <-p.exitOnce.Done():
			p.qmpClient.close()
			return
		}
	}()

	return nil
}

func (p *Process) Pause(ctx context.Context) error {
	ctx, childSpan := tracer.Start(ctx, "pause-stratovirt")
	defer childSpan.End()

	return p.qmpClient.stopVM(ctx)
}

// CreateSnapshot creates the VM state snapshot. Guest memory is exported
// separately through ExportMemory so Firecracker and StratoVirt share the
// existing incremental snapshot pipeline.
func (p *Process) CreateSnapshot(ctx context.Context, snapfilePath string) error {
	ctx, childSpan := tracer.Start(ctx, "create-snapshot-stratovirt")
	defer childSpan.End()

	dir, err := os.MkdirTemp(filepath.Dir(snapfilePath), ".stratovirt-snapshot-*")
	if err != nil {
		return fmt.Errorf("create stratovirt snapshot dir: %w", err)
	}
	defer os.RemoveAll(dir)

	if err := p.createSnapshotFromDir(ctx, dir); err != nil {
		return err
	}
	if err := packSnapshot(dir, snapfilePath); err != nil {
		return fmt.Errorf("pack stratovirt snapshot: %w", err)
	}

	p.ordinarySnapshotEpoch.Add(1)

	return nil
}

func (p *Process) createSnapshotFromDir(ctx context.Context, dir string) error {
	ctx, childSpan := tracer.Start(ctx, "create-snapshot-stratovirt-dir")
	defer childSpan.End()

	if dir == "" {
		return fmt.Errorf("stratovirt create snapshot: dir is empty")
	}

	if err := p.qmpClient.migrate(ctx, "file:"+dir+",memory=external"); err != nil {
		return fmt.Errorf("stratovirt migrate (snapshot save) failed: %w", err)
	}
	return nil
}

func (p *Process) Pid() (int, error) {
	proc := p.osProcess()
	if proc == nil {
		return 0, fmt.Errorf("stratovirt process not started")
	}

	return proc.Pid, nil
}

func (p *Process) osProcess() *os.Process {
	return vmm.OSProcess(p.cmd, p.spawned)
}

func (p *Process) waitCmd() error {
	return vmm.WaitCmd(p.cmd, p.spawned)
}

func (p *Process) Exit() *utils.ErrorOnce {
	return p.exitOnce
}

// SetResumeResources records the sandbox resource specs for the restore path,
// where Resume runs without a preceding Create. Called by the sandbox runtime
// before Resume.
func (p *Process) SetResumeResources(vcpuCount int64, memoryMB int64, hugePages bool) {
	p.vcpuCount = vcpuCount
	p.memoryMB = memoryMB
	p.hugePages = hugePages
}

// ResumeVM resumes a VM paused for an ordinary snapshot (QMP cont).
func (p *Process) ResumeVM(ctx context.Context) error {
	ctx, childSpan := tracer.Start(ctx, "resume-vm-stratovirt")
	defer childSpan.End()

	return p.qmpClient.resumeVM(ctx)
}

// OrdinarySnapshotEpoch counts the ordinary snapshots taken by this process.
func (p *Process) OrdinarySnapshotEpoch() uint64 {
	return p.ordinarySnapshotEpoch.Load()
}

func applyStratoVirtLogLevel(cmd *exec.Cmd, needConsoleInfo bool, debug bool) {
	base := cmd.Env
	if len(base) == 0 {
		base = os.Environ()
	}
	updated, changed := adjustStratoVirtLogLevel(base, needConsoleInfo, debug)
	if changed {
		cmd.Env = updated
	}
}

// adjustStratoVirtLogLevel tunes STRATOVIRT_LOG_LEVEL in a child environment:
//   - needConsoleInfo (Linux template provisioning / console logs): StratoVirt
//     emits -chardev redirect-to-log output at INFO level, so quieter values
//     (warn/error/off) are raised to info to keep provisioning from stalling.
//   - otherwise, when !debug and STRATOVIRT_LOG_LEVEL is unset/empty: default
//     to error so snapshot restores do not flood orchestrator logs with per-VM
//     INFO/WARN chatter while still honoring explicit operator overrides.
func adjustStratoVirtLogLevel(base []string, needConsoleInfo bool, debug bool) ([]string, bool) {
	val, hasNonEmpty := lookupEnvValue(base, stratoVirtLogLevelEnv)
	if needConsoleInfo {
		if !hasNonEmpty || !isQuieterThanInfo(val) {
			return base, false
		}
		return replaceOrAppendEnv(base, stratoVirtLogLevelEnv, stratoVirtConsoleMinLogLevel), true
	}
	if debug || hasNonEmpty {
		return base, false
	}
	return replaceOrAppendEnv(base, stratoVirtLogLevelEnv, stratoVirtRestoreLogLevel), true
}

func lookupEnvValue(environ []string, key string) (string, bool) {
	prefix := key + "="
	val := ""
	found := false
	for _, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			val = strings.TrimSpace(entry[len(prefix):])
			found = val != ""
		}
	}
	return val, found
}

func isQuieterThanInfo(level string) bool {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "warn", "warning", "error", "off":
		return true
	default:
		return false
	}
}

func replaceOrAppendEnv(environ []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(environ)+1)
	for _, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+value)
}
