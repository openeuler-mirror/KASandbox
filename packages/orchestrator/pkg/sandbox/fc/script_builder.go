//go:build linux

package fc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	txtTemplate "text/template"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/artifact"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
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

	helper := strings.TrimSpace(sb.builderConfig.FirecrackerNetnsExecHelper)
	if helper == "" || helper == "disabled" || helper == "ip-netns-exec" {
		return fmt.Sprintf("ip netns exec %s %s", args.NamespaceID, firecrackerArgs)
	}

	if rootfsPaths.TemplateID == "" || rootfsPaths.BuildID == "" || !netnsExecHelperUsable(helper) {
		return fmt.Sprintf("ip netns exec %s %s", args.NamespaceID, firecrackerArgs)
	}

	return fmt.Sprintf("%s %s %s", helper, args.NamespaceID, firecrackerArgs)
}

var (
	// usableNetnsExecHelpers caches by path whether the helper runs; WarmupPinnedMountNS probes it at startup.
	usableNetnsExecHelpers sync.Map
	// probeNetnsExecHelperMu makes the starts that come together wait for one probe of a helper.
	probeNetnsExecHelperMu sync.Mutex
)

const netnsExecHelperProbeTimeout = 5 * time.Second

// netnsExecHelperUsable reports whether the helper is an executable that runs; without one every start would fail
// (exit 127 or 126), so the script uses ip netns exec instead.
func netnsExecHelperUsable(path string) bool {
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
		zap.L().Warn("fc netns exec helper is not usable, starting firecracker with ip netns exec",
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

// PrepareVMArgv builds the full argv of the fc-netns-exec --prepare-vm mode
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

	helper := strings.TrimSpace(sb.builderConfig.FirecrackerNetnsExecHelper)

	return []string{
		helper, "--prepare-vm",
		"-sandbox-dir", args.SandboxDir,
		"-rootfs-src", args.HostRootfsPath,
		"-rootfs-name", args.SandboxRootfsFile,
		"-kernel-src", args.HostKernelPath,
		"-kernel-dir", args.SandboxKernelDir,
		"-kernel-name", args.SandboxKernelFile,
		args.NamespaceID,
		args.FirecrackerPath, "--api-sock", args.FirecrackerSocket,
	}
}
