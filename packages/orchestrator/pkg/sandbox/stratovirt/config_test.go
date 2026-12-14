package stratovirt

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func TestHostKernelPathUsesStratoVirtKernelsDir(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	builderConfig := cfg.BuilderConfig{
		HostKernelsDir:       "/fc-kernels",
		StratoVirtKernelsDir: tmpDir,
	}
	versions := Config{KernelVersion: "vmlinux-6.1.158", OsType: vmm.OsLinux}

	assert.Equal(t, filepath.Join(tmpDir, "vmlinux-6.1.158", SandboxKernelFile), versions.HostKernelPath(builderConfig))

	archPath := filepath.Join(tmpDir, "vmlinux-6.1.158", utils.TargetArch(), SandboxKernelFile)
	require.NoError(t, os.MkdirAll(filepath.Dir(archPath), 0o755))
	require.NoError(t, os.WriteFile(archPath, []byte("kernel"), 0o600))

	assert.Equal(t, archPath, versions.HostKernelPath(builderConfig))
}

func TestStratoVirtPathUsesStratoVirtVersionsDir(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	builderConfig := cfg.BuilderConfig{
		StratoVirtVersionsDir: tmpDir,
	}
	versions := Config{StratoVirtVersion: "v1.13.1"}

	assert.Equal(t, filepath.Join(tmpDir, "v1.13.1", StratoVirtBinaryName), versions.StratoVirtPath(builderConfig))

	archPath := filepath.Join(tmpDir, "v1.13.1", utils.TargetArch(), StratoVirtBinaryName)
	require.NoError(t, os.MkdirAll(filepath.Dir(archPath), 0o755))
	require.NoError(t, os.WriteFile(archPath, []byte("stratovirt"), 0o700))

	assert.Equal(t, archPath, versions.StratoVirtPath(builderConfig))
}
