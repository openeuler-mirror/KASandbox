//go:build linux

package fc

import (
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
)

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
