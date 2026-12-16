package stratovirt

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

const (
	StratoVirtBinaryName = "stratovirt"
	SandboxKernelFile    = "vmlinux.bin"
	SandboxRootfsFile    = "rootfs.ext4"

	entropyBytesSize    int64 = 1024
	entropyRefillTime   int64 = 100
	entropyOneTimeBurst int64 = 0
)

type Config struct {
	KernelVersion     string
	StratoVirtVersion string
	OsType            vmm.OsType
	AndroidVersion    vmm.AndroidVersion
}

func (t Config) SandboxKernelDir() string {
	return t.KernelVersion
}

// HostKernelPath returns the Linux guest kernel path ({version}/{arch}/vmlinux.bin, falling back to {version}/vmlinux.bin).
func (t Config) HostKernelPath(config cfg.BuilderConfig) string {
	archPath := filepath.Join(config.StratoVirtKernelsDir, t.KernelVersion, utils.TargetArch(), SandboxKernelFile)
	if _, err := os.Stat(archPath); err == nil {
		return archPath
	} else if !errors.Is(err, os.ErrNotExist) {
		return archPath
	}

	return filepath.Join(config.StratoVirtKernelsDir, t.KernelVersion, SandboxKernelFile)
}

// StratoVirtPath returns the StratoVirt binary path ({version}/{arch}/stratovirt, falling back to {version}/stratovirt).
func (t Config) StratoVirtPath(config cfg.BuilderConfig) string {
	archPath := filepath.Join(config.StratoVirtVersionsDir, t.StratoVirtVersion, utils.TargetArch(), StratoVirtBinaryName)
	if _, err := os.Stat(archPath); err == nil {
		return archPath
	} else if !errors.Is(err, os.ErrNotExist) {
		return archPath
	}

	return filepath.Join(config.StratoVirtVersionsDir, t.StratoVirtVersion, StratoVirtBinaryName)
}
