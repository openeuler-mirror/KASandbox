package stratovirt

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
)

func TestLinuxRestoreCommand(t *testing.T) {
	t.Parallel()

	config, err := cfg.ParseBuilder()
	require.NoError(t, err)
	config.SandboxDir = "/fc-vm"
	helper := filepath.Join(t.TempDir(), "vmm-netns-exec")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nexit 2\n"), 0o755))
	config.VMMNetnsExecHelper = helper
	config.StratoVirtVersionsDir = "/stratovirt-versions"
	builder := NewCommandBuilder(config)
	versions := Config{KernelVersion: "6.1.158", StratoVirtVersion: "dev", OsType: vmm.OsLinux}
	files := (&storage.CachePaths{}).NewSandboxFilesWithStaticID("test", "build")
	slot := &network.Slot{Idx: 7}
	incoming := "file:/snapshots/test,memory=external,uffd_sock=/tmp/test.sock"
	bootArgs := "panic=1 marker='a b'"
	const drive = "file=/fc-vm/rootfs.ext4,id=rootfs,readonly=off,aio=off,direct=off"

	expectedMachine := "type=virt"
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "386" {
		expectedMachine = "type=q35"
	}

	restore := builder.Build(versions, files, slot, bootArgs, false, 1024, 1, false, incoming, 3, 0, "")
	require.Equal(t, config.VMMNetnsExecHelper, restore.PrepareArgv[0])
	require.Contains(t, restore.PrepareArgv, "--prepare-vm")
	require.Contains(t, restore.PrepareArgv, "ns-7")
	require.Contains(t, restore.PrepareArgv, "/stratovirt-versions/dev/stratovirt")
	require.Contains(t, restore.PrepareArgv, expectedMachine)
	require.Contains(t, restore.PrepareArgv, bootArgs)
	require.Contains(t, restore.PrepareArgv, drive)
	require.Contains(t, restore.PrepareArgv, "tap,id=netdev,ifname="+slot.TapName())
	require.Contains(t, restore.PrepareArgv, "virtio-rng-pci,id=rng0,rng=objrng0,bus=pcie.0,addr=0x5,max-bytes=1024,period=100")
	require.Contains(t, restore.PrepareArgv, "virtio-blk-pci,drive=rootfs,id=blk,bus=pcie.0,addr=0x2")
	require.Contains(t, restore.PrepareArgv, "virtio-net-pci,netdev=netdev,id="+slot.VpeerName()+",bus=pcie.0,addr=0x8,mac="+slot.TapMAC())
	require.Contains(t, restore.PrepareArgv, "vhost-vsock-pci,id=vsock0,bus=pcie.0,addr=0x6,guest-cid=3")
	require.NotContains(t, restore.PrepareArgv, "virtconsole,id=console0,chardev=console0")
	require.Equal(t, []string{"-incoming", incoming}, restore.PrepareArgv[len(restore.PrepareArgv)-2:])
	require.Contains(t, restore.Value, quoteShellArg(helper)+" 'ns-7' ")
	require.Contains(t, restore.Value, quoteShellArg(incoming))
	require.Contains(t, restore.Value, quoteShellArg(drive))

	restoreWithTapFD := builder.Build(versions, files, slot, bootArgs, false, 1024, 1, false, incoming, 3, 4, "")
	require.Contains(t, restoreWithTapFD.PrepareArgv, "tap,id=netdev,fd=4")
	require.Contains(t, restoreWithTapFD.Value, quoteShellArg("tap,id=netdev,ifname="+slot.TapName()))
	require.NotContains(t, restoreWithTapFD.Value, "fd=4")
	require.NotContains(t, restore.PrepareArgv, "-mem-path")

	svVersionsDir := t.TempDir()
	svBinDir := filepath.Join(svVersionsDir, versions.StratoVirtVersion)
	require.NoError(t, os.MkdirAll(svBinDir, 0o755))
	svBinPath := filepath.Join(svBinDir, StratoVirtBinaryName)
	probeConfig := config
	probeConfig.StratoVirtVersionsDir = svVersionsDir
	probeBuilder := NewCommandBuilder(probeConfig)

	require.NoError(t, os.WriteFile(svBinPath, []byte("older stratovirt without preset options"), 0o755))
	legacyRestore := probeBuilder.Build(versions, files, slot, bootArgs, false, 1024, 1, false, incoming, 3, 4, "")
	require.Contains(t, legacyRestore.PrepareArgv, "tap,id=netdev,fd=4")

	require.NoError(t, os.WriteFile(svBinPath, []byte("partial stratovirt build with "+stratoVirtPresetVnetHdrOption), 0o755))
	partialRestore := probeBuilder.Build(versions, files, slot, bootArgs, false, 1024, 1, false, incoming, 3, 4, "")
	require.Contains(t, partialRestore.PrepareArgv, "tap,id=netdev,fd=4")

	require.NoError(t, os.WriteFile(svBinPath, []byte("stratovirt supporting "+stratoVirtPresetVnetHdrOption+" and "+stratoVirtPresetOffloadOption), 0o755))
	presetRestore := probeBuilder.Build(versions, files, slot, bootArgs, false, 1024, 1, false, incoming, 3, 4, "")
	require.Contains(t, presetRestore.PrepareArgv, "tap,id=netdev,fd=4,preset-vnet-hdr=12,preset-offload=0x17")
	require.Contains(t, presetRestore.Value, quoteShellArg("tap,id=netdev,ifname="+slot.TapName()))
	require.NotContains(t, presetRestore.Value, "preset-vnet-hdr")

	// A shared memfd baseline must reach StratoVirt on both the helper and the
	// shell launcher paths.
	sharedMem := builder.Build(versions, files, slot, bootArgs, false, 1024, 1, false, incoming, 3, 0, "/proc/1/fd/7")
	require.Contains(t, sharedMem.PrepareArgv, "-mem-path")
	require.Contains(t, sharedMem.PrepareArgv, "/proc/1/fd/7")
	require.Contains(t, sharedMem.Value, quoteShellArg("-mem-path"))
	require.Contains(t, sharedMem.Value, quoteShellArg("/proc/1/fd/7"))

	coldBoot := builder.Build(versions, files, slot, bootArgs, true, 1024, 1, false, "", 0, 0, "")
	require.Empty(t, coldBoot.PrepareArgv)
	require.Contains(t, coldBoot.Value, "ip netns exec 'ns-7' ")
	require.Contains(t, coldBoot.Value, quoteShellArg(expectedMachine))
	require.Contains(t, coldBoot.Value, quoteShellArg(drive))
	require.Contains(t, coldBoot.Value, quoteShellArg("redirect-to-log"))
}

func TestLinuxNetdevArg(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "tap,id=netdev,ifname=tap0", linuxNetdevArg("tap0", 0, false))
	assert.Equal(t, "tap,id=netdev,fd=4", linuxNetdevArg("tap0", 4, false))
	assert.Equal(t, "tap,id=netdev,fd=4,preset-vnet-hdr=12,preset-offload=0x17", linuxNetdevArg("tap0", 4, true))
}

func TestDefaultKernelArgsUsesSerialConsoleForVirt(t *testing.T) {
	t.Parallel()

	args := defaultKernelArgs("/sbin/init", "10.0.0.2", vmm.ProcessOptions{KernelLogs: true})

	expectedConsole := "ttyAMA0"
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "386" {
		expectedConsole = "ttyS0"
	}

	assert.Equal(t, expectedConsole, args["console"])
	assert.Equal(t, "5", args["loglevel"])
	_, hasQuiet := args["quiet"]
	assert.False(t, hasQuiet)
	_, hasPCIOff := args["pci"]
	assert.False(t, hasPCIOff)
}

func TestDefaultKernelArgs_CmdlineArgsOverlaid(t *testing.T) {
	t.Parallel()

	base := defaultKernelArgs("/sbin/init", "10.0.0.2", vmm.ProcessOptions{})
	got := defaultKernelArgs("/sbin/init", "10.0.0.2", vmm.ProcessOptions{
		CmdlineArgs: map[string]string{
			"psi":                              "1",
			"systemd.unified_cgroup_hierarchy": "1",
			"nokaslr":                          "",
		},
	})

	require.Equal(t, "1", got["psi"])
	require.Equal(t, "1", got["systemd.unified_cgroup_hierarchy"])
	_, hasNoKASLR := got["nokaslr"]
	require.True(t, hasNoKASLR)
	assert.Contains(t, got.String(), "psi=1")
	assert.Contains(t, got.String(), "systemd.unified_cgroup_hierarchy=1")
	assert.Contains(t, got.String(), "nokaslr")

	delete(got, "psi")
	delete(got, "systemd.unified_cgroup_hierarchy")
	delete(got, "nokaslr")
	assert.Equal(t, base, got, "nothing outside the supplied args may change")
}

func TestDefaultKernelArgs_ReservedKeyRejectsWholeOverlay(t *testing.T) {
	t.Parallel()

	want := defaultKernelArgs("/sbin/init", "10.0.0.2", vmm.ProcessOptions{}).String()
	got := defaultKernelArgs("/sbin/init", "10.0.0.2", vmm.ProcessOptions{
		CmdlineArgs: map[string]string{
			"psi":                              "1",
			"systemd.unified_cgroup_hierarchy": "1",
			"init":                             "/evil",
		},
	})

	assert.Equal(t, want, got.String(), "a rejected overlay must leave the default cmdline unchanged")
	assert.NotContains(t, got.String(), "/evil")
	assert.NotContains(t, got.String(), "psi=1")
	assert.NotContains(t, got.String(), "systemd.unified_cgroup_hierarchy=1")
}

func TestDefaultKernelArgs_EmptyCmdlineArgsUnchanged(t *testing.T) {
	t.Parallel()

	want := defaultKernelArgs("/sbin/init", "10.0.0.2", vmm.ProcessOptions{}).String()
	got := defaultKernelArgs("/sbin/init", "10.0.0.2", vmm.ProcessOptions{
		CmdlineArgs: map[string]string{},
	}).String()

	assert.Equal(t, want, got)
}
