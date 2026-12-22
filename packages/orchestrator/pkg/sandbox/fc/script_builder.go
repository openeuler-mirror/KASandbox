//go:build linux

package fc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	txtTemplate "text/template"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/artifact"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// startScriptArgs represents the arguments for the start script template
type startScriptArgs struct {
	SandboxDir string

	HostKernelPath    string
	SandboxKernelDir  string
	SandboxKernelFile string

	HostRootfsPath             string
	DeprecatedSandboxRootfsDir string
	SandboxRootfsFile          string

	NamespaceID        string
	FirecrackerPath    string
	FirecrackerSocket  string
	FirecrackerCommand string
}

// StartScriptResult contains the generated script and computed paths
type StartScriptResult struct {
	// Value is the generated firecracker start script
	Value string

	// RootfsPath is the computed rootfs path (with backward compatibility)
	RootfsPath string

	// KernelPath is the computed kernel path
	KernelPath string
}

const startScriptV1 = `mount --make-rprivate / &&

mount -t tmpfs tmpfs {{ .DeprecatedSandboxRootfsDir }} -o X-mount.mkdir &&
ln -s {{ .HostRootfsPath }} {{ .DeprecatedSandboxRootfsDir }}/{{ .SandboxRootfsFile }} &&

mount -t tmpfs tmpfs {{ .SandboxDir }}/{{ .SandboxKernelDir }} -o X-mount.mkdir &&
ln -s {{ .HostKernelPath }} {{ .SandboxDir }}/{{ .SandboxKernelDir }}/{{ .SandboxKernelFile }} &&

{{ .FirecrackerCommand }}`

const startScriptV2 = `mount --make-rprivate / &&
mount -t tmpfs tmpfs {{ .SandboxDir }} -o X-mount.mkdir &&

ln -s {{ .HostRootfsPath }} {{ .SandboxDir }}/{{ .SandboxRootfsFile }} &&

mkdir -p {{ .SandboxDir }}/{{ .SandboxKernelDir }} &&
ln -s {{ .HostKernelPath }} {{ .SandboxDir }}/{{ .SandboxKernelDir }}/{{ .SandboxKernelFile }} &&

{{ .FirecrackerCommand }}`

// StartScriptBuilder handles the creation and execution of firecracker start scripts
type StartScriptBuilder struct {
	builderConfig cfg.BuilderConfig
	templateV1    *txtTemplate.Template
	templateV2    *txtTemplate.Template
}

// NewStartScriptBuilder creates a new StartScriptBuilder instance
func NewStartScriptBuilder(builderConfig cfg.BuilderConfig) *StartScriptBuilder {
	templateV1 := txtTemplate.Must(txtTemplate.New("fc-start-v1").Parse(startScriptV1))
	templateV2 := txtTemplate.Must(txtTemplate.New("fc-start-v2").Parse(startScriptV2))

	return &StartScriptBuilder{
		builderConfig: builderConfig,
		templateV1:    templateV1,
		templateV2:    templateV2,
	}
}

// buildArgs prepares the arguments for the start script template
func (sb *StartScriptBuilder) buildArgs(
	versions Config,
	files *storage.SandboxFiles,
	rootfsPaths RootfsPaths,
	namespaceID string,
) startScriptArgs {
	args := startScriptArgs{
		// General
		SandboxDir: sb.builderConfig.SandboxDir,

		// Kernel
		HostKernelPath:    versions.HostKernelPath(sb.builderConfig),
		SandboxKernelDir:  versions.SandboxKernelDir(),
		SandboxKernelFile: artifact.KernelFileName,

		// Rootfs
		HostRootfsPath:             files.SandboxCacheRootfsLinkPath(sb.builderConfig.StorageConfig),
		DeprecatedSandboxRootfsDir: rootfsPaths.DeprecatedSandboxRootfsDir(),
		SandboxRootfsFile:          artifact.RootfsFileName,

		// FC
		NamespaceID:       namespaceID,
		FirecrackerPath:   versions.FirecrackerPath(sb.builderConfig),
		FirecrackerSocket: files.SandboxFirecrackerSocketPath(),
	}
	args.FirecrackerCommand = sb.firecrackerCommand(args, rootfsPaths)

	return args
}

func (sb *StartScriptBuilder) firecrackerCommand(args startScriptArgs, rootfsPaths RootfsPaths) string {
	firecrackerArgs := fmt.Sprintf("%s --api-sock %s",
		args.FirecrackerPath,
		args.FirecrackerSocket,
	)

	helper := strings.TrimSpace(sb.builderConfig.VMMNetnsExecHelper)
	if helper == "" || helper == "disabled" || helper == "ip-netns-exec" {
		return fmt.Sprintf("ip netns exec %s %s", args.NamespaceID, firecrackerArgs)
	}

	if rootfsPaths.TemplateID == "" || rootfsPaths.BuildID == "" || !vmm.NetnsExecHelperUsable(helper) {
		return fmt.Sprintf("ip netns exec %s %s", args.NamespaceID, firecrackerArgs)
	}

	return fmt.Sprintf("%s %s %s", helper, args.NamespaceID, firecrackerArgs)
}

// GenerateScript builds and executes the start script template with the provided arguments
func (sb *StartScriptBuilder) GenerateScript(args startScriptArgs, rootfsPaths RootfsPaths) (string, error) {
	var scriptBuffer bytes.Buffer

	// Choose the appropriate template based on the rootfs version
	var template *txtTemplate.Template
	if rootfsPaths.TemplateVersion <= 1 {
		template = sb.templateV1
	} else {
		template = sb.templateV2
	}

	err := template.Execute(&scriptBuffer, args)
	if err != nil {
		return "", fmt.Errorf("error executing fc start script template: %w", err)
	}

	return scriptBuffer.String(), nil
}

// Build creates a complete StartScriptResult with script, args, and computed paths
func (sb *StartScriptBuilder) Build(
	versions Config,
	files *storage.SandboxFiles,
	rootfsPaths RootfsPaths,
	namespaceID string,
) (*StartScriptResult, error) {
	args := sb.buildArgs(versions, files, rootfsPaths, namespaceID)

	script, err := sb.GenerateScript(args, rootfsPaths)
	if err != nil {
		return nil, err
	}

	rootfsPath := sb.getRootfsPath(args, rootfsPaths)
	kernelPath := sb.getKernelPath(args)

	return &StartScriptResult{
		Value:      script,
		RootfsPath: rootfsPath,
		KernelPath: kernelPath,
	}, nil
}

// getRootfsPath returns the rootfs path based on the script args, with backward compatibility
func (sb *StartScriptBuilder) getRootfsPath(args startScriptArgs, rootfsPaths RootfsPaths) string {
	rootfsPath := filepath.Join(args.SandboxDir, args.SandboxRootfsFile)
	if rootfsPaths.TemplateVersion <= 1 {
		rootfsPath = filepath.Join(args.DeprecatedSandboxRootfsDir, args.SandboxRootfsFile)
	}

	return rootfsPath
}

// getKernelPath returns the kernel path based on the script args
func (sb *StartScriptBuilder) getKernelPath(args startScriptArgs) string {
	return filepath.Join(args.SandboxDir, args.SandboxKernelDir, args.SandboxKernelFile)
}

// PrepareVMArgv builds the full argv of the vmm-netns-exec --prepare-vm mode
// (the helper and the firecracker command), which moves the bash preparation
// chain of the V2 start script into the helper. Only for the V2 layout; V1 and
// template build VMs keep the script.
func (sb *StartScriptBuilder) PrepareVMArgv(
	versions Config,
	files *storage.SandboxFiles,
	rootfsPaths RootfsPaths,
	namespaceID string,
) []string {
	args := sb.buildArgs(versions, files, rootfsPaths, namespaceID)

	prep := vmm.PrepareVM{
		SandboxDir:   args.SandboxDir,
		RootfsSource: args.HostRootfsPath,
		RootfsName:   args.SandboxRootfsFile,
		KernelSource: args.HostKernelPath,
		KernelDir:    args.SandboxKernelDir,
		KernelName:   args.SandboxKernelFile,
	}

	return prep.Argv(sb.builderConfig.VMMNetnsExecHelper, args.NamespaceID,
		args.FirecrackerPath, "--api-sock", args.FirecrackerSocket)
}

const fcTapFDEnv = "FC_TAP_FD"

// fcBinaryMarkers caches what firecrackerHas found, by binary and marker: builds of one version differ in features.
var fcBinaryMarkers sync.Map

type fcBinaryKey struct {
	path   string
	size   int64
	mtime  int64
	marker string
}

type binaryProbe struct {
	once  sync.Once
	found bool
}

// firecrackerHas reports whether the Firecracker binary at path contains marker, read once per path, size and mtime.
func firecrackerHas(path, marker string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	key := fcBinaryKey{path: path, size: info.Size(), mtime: info.ModTime().UnixNano(), marker: marker}
	v, ok := fcBinaryMarkers.Load(key)
	if !ok {
		v, _ = fcBinaryMarkers.LoadOrStore(key, &binaryProbe{})
	}
	probe := v.(*binaryProbe)
	probe.once.Do(func() {
		data, err := os.ReadFile(path)
		if err != nil {
			// Do not cache a failed read either: the next start reads again.
			fcBinaryMarkers.CompareAndDelete(key, probe)

			return
		}
		probe.found = bytes.Contains(data, []byte(marker))
	})

	return probe.found
}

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
	// A held tap queue (E2B_PAUSE_DEFER_VMM_EXIT) goes to a Firecracker that reads FC_TAP_FD; any other opens the released tap by name.
	var tapQueue *os.File
	var tapEnv []string
	if slot != nil && slot.HoldsTapQueue() {
		if firecrackerHas(fcPath, fcTapFDEnv) {
			tapQueue = slot.TakeTapQueue()
			tapEnv = []string{fcTapFDEnv + "=4", fmt.Sprintf("FC_TAP_OFFLOAD=%d", network.TapQueueOffload)}
		} else {
			slot.ReleaseHeldTap(ctx)
			fallback.Note(ctx, "network.tap_hold", "firecracker")
		}
	}
	return vmm.BuildStartCommand(ctx, execCtx, vmm.StartCommandOptions{
		MetricPrefix:    "fc",
		Helper:          config.VMMNetnsExecHelper,
		StartScript:     startScript,
		PrepareArgv:     prepArgv,
		RestoredSandbox: restoredSandbox,
		Slot:            slot,
		TapQueue:        tapQueue,
		TapEnv:          tapEnv,
	})
}

// ReleaseStartFiles closes the files of a Firecracker never started: a tap queue left open takes the slot's traffic.
func (p *Process) ReleaseStartFiles() {
	if p.closeNetnsFD != nil {
		p.closeNetnsFD()
	}
}

// orchestrator.helper.alive reports the spawners and the mount namespace holder. The holder is not started again: a
// later one would copy the host mounts of that moment, such as a template build's, and keep them alive.
var _ = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc").
	Int64ObservableGauge("orchestrator.helper.alive",
		metric.WithDescription("Helper processes that run: helper, and for the spawners also the places"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if configured, live := vmm.SpawnerStatus(); configured > 0 {
				o.Observe(live, metric.WithAttributes(attribute.String("helper", "vmm_spawner"), attribute.Int("of", configured)))
			}
			if started, running := vmm.MountNSHolderStatus(); started {
				var alive int64
				if running {
					alive = 1
				}
				o.Observe(alive, metric.WithAttributes(attribute.String("helper", "mount_ns_holder")))
			}

			return nil
		})))
