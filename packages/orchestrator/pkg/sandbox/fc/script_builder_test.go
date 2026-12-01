//go:build linux

package fc

import (
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
)

func TestStartScriptBuilder_Build(t *testing.T) {
	t.Parallel()
	config, err := cfg.ParseBuilder()
	require.NoError(t, err)
	// The default helper path does not exist on test hosts.
	usableNetnsExecHelpers.Store(config.FirecrackerNetnsExecHelper, struct{}{})

	tests := []struct {
		name                  string
		versions              Config
		files                 *storage.SandboxFiles
		rootfsPaths           RootfsPaths
		namespaceID           string
		expectedRootfsPath    string
		expectedKernelPath    string
		expectedScriptContent []string // parts that should be in the generated script
	}{
		{
			name: "basic_build_with_version_2",
			versions: Config{
				KernelVersion:      "6.1.0",
				FirecrackerVersion: "1.4.0",
			},
			files: createTestSandboxFiles("test-sandbox", "static-id"),
			rootfsPaths: RootfsPaths{
				TemplateVersion: 2,
				TemplateID:      "template-123",
				BuildID:         "build-456",
			},
			namespaceID:        "ns-789",
			expectedRootfsPath: "/fc-vm/rootfs.ext4",
			expectedKernelPath: "/fc-vm/6.1.0/vmlinux.bin",
			expectedScriptContent: []string{
				"mount --make-rprivate /",
				"mount -t tmpfs tmpfs /fc-vm -o X-mount.mkdir",
				"ln -s /orchestrator/sandbox/rootfs-test-sandbox-static-id.link /fc-vm/rootfs.ext4",
				"mkdir -p /fc-vm/6.1.0",
				"ln -s /fc-kernels/6.1.0/vmlinux.bin /fc-vm/6.1.0/vmlinux.bin",
				"/opt/e2b-infra/bin/fc-netns-exec ns-789 /fc-versions/1.4.0/firecracker --api-sock",
				"fc-test-sandbox-static-id.sock",
			},
		},
		{
			name: "build_with_version_1_backward_compatibility",
			versions: Config{
				KernelVersion:      "5.10.0",
				FirecrackerVersion: "1.3.0",
			},
			files: createTestSandboxFiles("legacy-sandbox", "legacy-id"),
			rootfsPaths: RootfsPaths{
				TemplateVersion: 1,
				TemplateID:      "legacy-template",
				BuildID:         "legacy-build",
			},
			namespaceID:        "legacy-ns",
			expectedRootfsPath: "/mnt/disks/fc-envs/v1/legacy-template/builds/legacy-build/rootfs.ext4",
			expectedKernelPath: "/fc-vm/5.10.0/vmlinux.bin",
			expectedScriptContent: []string{
				"mount --make-rprivate /",
				"mount -t tmpfs tmpfs /mnt/disks/fc-envs/v1/legacy-template/builds/legacy-build -o X-mount.mkdir",
				"ln -s /orchestrator/sandbox/rootfs-legacy-sandbox-legacy-id.link /mnt/disks/fc-envs/v1/legacy-template/builds/legacy-build/rootfs.ext4",
				"mount -t tmpfs tmpfs /fc-vm/5.10.0 -o X-mount.mkdir",
				"ln -s /fc-kernels/5.10.0/vmlinux.bin /fc-vm/5.10.0/vmlinux.bin",
				"/opt/e2b-infra/bin/fc-netns-exec legacy-ns /fc-versions/1.3.0/firecracker --api-sock",
				"fc-legacy-sandbox-legacy-id.sock",
			},
		},
		{
			name: "different_kernel_and_firecracker_versions",
			versions: Config{
				KernelVersion:      "6.2.1",
				FirecrackerVersion: "1.5.0-beta",
			},
			files: createTestSandboxFiles("custom-sandbox", "custom-id"),
			rootfsPaths: RootfsPaths{
				TemplateVersion: 2,
				TemplateID:      "custom-template",
				BuildID:         "custom-build",
			},
			namespaceID:        "custom-ns-id",
			expectedRootfsPath: "/fc-vm/rootfs.ext4",
			expectedKernelPath: "/fc-vm/6.2.1/vmlinux.bin",
			expectedScriptContent: []string{
				"mkdir -p /fc-vm/6.2.1",
				"ln -s /fc-kernels/6.2.1/vmlinux.bin /fc-vm/6.2.1/vmlinux.bin",
				"/opt/e2b-infra/bin/fc-netns-exec custom-ns-id /fc-versions/1.5.0-beta/firecracker --api-sock",
				"fc-custom-sandbox-custom-id.sock",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			builder := NewStartScriptBuilder(config)

			// Call Build function directly with the four parameters
			result, err := builder.Build(tt.versions, tt.files, tt.rootfsPaths, tt.namespaceID)
			require.NoError(t, err)
			require.NotNil(t, result)

			// Test computed paths
			assert.Equal(t, tt.expectedRootfsPath, result.RootfsPath)
			assert.Equal(t, tt.expectedKernelPath, result.KernelPath)

			// Test that script is not empty
			assert.NotEmpty(t, result.Value)

			// Test that script contains expected content
			for _, expected := range tt.expectedScriptContent {
				if !strings.Contains(result.Value, expected) {
					t.Errorf("Script should contain expected content: %s\nActual script:\n%s", expected, result.Value)
				}
			}

			// Test script structure - should have all major sections
			if !strings.Contains(result.Value, "mount --make-rprivate /") {
				t.Error("Script should start with mount command")
			}
			if !strings.Contains(result.Value, "firecracker --api-sock") {
				t.Error("Script should end with firecracker execution")
			}

			// Test that the script has proper formatting (should not have extra spaces or newlines)
			lines := strings.Split(result.Value, "\n")
			if len(lines) <= 1 {
				t.Error("Script should have multiple lines")
			}
		})
	}
}

// createTestSandboxFiles creates a SandboxFiles instance for testing
func createTestSandboxFiles(sandboxID, staticID string) *storage.SandboxFiles {
	paths := storage.Paths{
		BuildID: "test-build",
	}

	cachePaths := storage.CachePaths{
		Paths:           paths,
		CacheIdentifier: "test-cache-id",
	}

	return cachePaths.NewSandboxFilesWithStaticID(sandboxID, staticID)
}

func TestFirecrackerCommandFallsBackWithoutHelper(t *testing.T) {
	t.Parallel()
	config, err := cfg.ParseBuilder()
	require.NoError(t, err)
	paths := RootfsPaths{TemplateID: "t", BuildID: "b"}
	args := startScriptArgs{NamespaceID: "ns-1", FirecrackerPath: "/fc/firecracker", FirecrackerSocket: "/tmp/fc.sock"}

	config.FirecrackerNetnsExecHelper = filepath.Join(t.TempDir(), "missing")
	require.Equal(t, "ip netns exec ns-1 /fc/firecracker --api-sock /tmp/fc.sock",
		NewStartScriptBuilder(config).firecrackerCommand(args, paths))

	// Executable, but not in a format this host runs, as a helper built for
	// another architecture.
	foreign := filepath.Join(t.TempDir(), "fc-netns-exec")
	require.NoError(t, os.WriteFile(foreign, []byte{0x7f, 'E', 'L', 'F', 0, 0, 0, 0}, 0o755))
	config.FirecrackerNetnsExecHelper = foreign
	require.Equal(t, "ip netns exec ns-1 /fc/firecracker --api-sock /tmp/fc.sock",
		NewStartScriptBuilder(config).firecrackerCommand(args, paths))

	// Runs, but not as the helper does: only the usage exit 2 counts.
	notFound := filepath.Join(t.TempDir(), "fc-netns-exec")
	require.NoError(t, os.WriteFile(notFound, []byte("#!/bin/sh\nexit 127\n"), 0o755))
	config.FirecrackerNetnsExecHelper = notFound
	require.Equal(t, "ip netns exec ns-1 /fc/firecracker --api-sock /tmp/fc.sock",
		NewStartScriptBuilder(config).firecrackerCommand(args, paths))

	// Exits 2 without arguments, as the real helper does.
	helper := filepath.Join(t.TempDir(), "fc-netns-exec")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nexit 2\n"), 0o755))
	config.FirecrackerNetnsExecHelper = helper
	require.Equal(t, helper+" ns-1 /fc/firecracker --api-sock /tmp/fc.sock",
		NewStartScriptBuilder(config).firecrackerCommand(args, paths))
}

func TestFirecrackerCommandFindsAHelperInPath(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fc-netns-exec-in-path"), []byte("#!/bin/sh\nexit 2\n"), 0o755))
	t.Setenv("PATH", dir)

	config, err := cfg.ParseBuilder()
	require.NoError(t, err)
	config.FirecrackerNetnsExecHelper = "fc-netns-exec-in-path"
	args := startScriptArgs{NamespaceID: "ns-1", FirecrackerPath: "/fc/firecracker", FirecrackerSocket: "/tmp/fc.sock"}

	require.Equal(t, "fc-netns-exec-in-path ns-1 /fc/firecracker --api-sock /tmp/fc.sock",
		NewStartScriptBuilder(config).firecrackerCommand(args, RootfsPaths{TemplateID: "t", BuildID: "b"}))
}

func TestNetnsExecHelperArch(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, checkNetnsExecHelperArch(self))

	script := filepath.Join(t.TempDir(), "helper.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexit 2\n"), 0o755))
	require.NoError(t, checkNetnsExecHelperArch(script))

	// An ELF header for the other architecture, as qemu-user would run it.
	other := elf.EM_AARCH64
	if runtime.GOARCH == "arm64" {
		other = elf.EM_X86_64
	}
	hdr := make([]byte, 64)
	copy(hdr, []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)})
	binary.LittleEndian.PutUint16(hdr[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(hdr[18:], uint16(other))
	binary.LittleEndian.PutUint32(hdr[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(hdr[52:], 64)
	foreign := filepath.Join(t.TempDir(), "helper")
	require.NoError(t, os.WriteFile(foreign, hdr, 0o755))
	require.ErrorContains(t, checkNetnsExecHelperArch(foreign), "built for")
}
