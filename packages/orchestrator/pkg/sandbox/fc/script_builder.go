//go:build linux

package fc

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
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
	usableNetnsExecHelpers sync.Map
	// unusableNetnsExecHelpers holds when a helper was last found unusable,
	// so a broken one is not run again on every start.
	unusableNetnsExecHelpers sync.Map
	missingNetnsExecHelper   sync.Once
	// probeNetnsExecHelperMu lets one start probe a helper while the starts
	// that come with it wait for the cached result.
	probeNetnsExecHelperMu sync.Mutex
)

const (
	netnsExecHelperRecheck      = time.Minute
	netnsExecHelperProbeTimeout = 5 * time.Second
)

// netnsExecHelperUsable reports whether the helper is an executable file that
// runs. The start script falls back to ip netns exec otherwise: the pinned
// mount namespace falls back to running the same script, so a node without a
// working helper would fail every sandbox start, with exit code 127 when it is
// missing and 126 when it is built for another architecture. The helper is
// run once without arguments, which prints its usage and exits 2. A usable
// helper is remembered; an unusable one is checked again after a minute, so
// one installed or fixed later is picked up. A helper that could not be
// started for want of resources is probed again on the next start: the
// fallback can fail too, and only that start should pay for it.
func netnsExecHelperUsable(path string) bool {
	if usable, known := knownNetnsExecHelper(path); known {
		return usable
	}

	probeNetnsExecHelperMu.Lock()
	defer probeNetnsExecHelperMu.Unlock()
	if usable, known := knownNetnsExecHelper(path); known {
		return usable
	}

	// LookPath checks a path for an executable file and looks a bare name up
	// in PATH, as the start script's shell does.
	resolved, err := exec.LookPath(path)
	lasting := true
	if err == nil {
		lasting, err = probeNetnsExecHelper(resolved)
	}
	if err != nil {
		if lasting {
			unusableNetnsExecHelpers.Store(path, time.Now())
		}
		missingNetnsExecHelper.Do(func() {
			zap.L().Warn("fc netns exec helper is not usable, starting firecracker with ip netns exec",
				zap.String("path", path), zap.Error(err))
		})

		return false
	}
	unusableNetnsExecHelpers.Delete(path)
	usableNetnsExecHelpers.Store(path, struct{}{})

	return true
}

func knownNetnsExecHelper(path string) (usable, known bool) {
	if _, ok := usableNetnsExecHelpers.Load(path); ok {
		return true, true
	}
	if at, ok := unusableNetnsExecHelpers.Load(path); ok && time.Since(at.(time.Time)) < netnsExecHelperRecheck {
		return false, true
	}

	return false, false
}

// probeNetnsExecHelper runs the helper without arguments. It prints its usage
// and exits 2; anything else, such as 126 for a binary of another
// architecture, 127, a signal or no exit within the timeout, means it cannot
// run here. lasting is false when the helper could not be started for a
// reason that says nothing about it, such as fork failing with EAGAIN.
func probeNetnsExecHelper(path string) (lasting bool, err error) {
	if err := checkNetnsExecHelperArch(path); err != nil {
		return true, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), netnsExecHelperProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, path)
	cmd.Env = append(os.Environ(), "GOMAXPROCS=1")
	err = cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr) && exitErr.ExitCode() == 2:
		return false, nil
	case err == nil:
		return true, errors.New("exited 0 without arguments, expected the usage exit 2")
	case errors.As(err, &exitErr), ctx.Err() != nil,
		errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOEXEC):
		return true, err
	default:
		return false, err
	}
}

var netnsExecHelperMachine = map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}

// checkNetnsExecHelperArch rejects an ELF helper built for another
// architecture, which a binfmt handler such as qemu-user would run, slowly,
// with the usage exit 2. Files that are not ELF, such as scripts, are left to
// the probe.
func checkNetnsExecHelperArch(path string) error {
	want, ok := netnsExecHelperMachine[runtime.GOARCH]
	if !ok {
		return nil
	}
	f, err := elf.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if f.Machine != want {
		return fmt.Errorf("built for %s, this host runs %s", f.Machine, want)
	}

	return nil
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
