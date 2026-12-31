//go:build linux

package network

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/google/nftables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
)

// These tests set up slots in pod netns of their own; they need root, iptables and /dev/net/tun.

// podNetNS returns the path of a new netns.
func podNetNS(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("iptables"); err != nil {
		t.Skipf("needs iptables: %v", err)
	}
	path := filepath.Join(t.TempDir(), "pod")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	mountNetNS(t, path)

	return path
}

// mountNetNS puts a new netns under path.
func mountNetNS(t *testing.T, path string) {
	t.Helper()
	// Do runs in a thread that it puts back into the netns of the tests afterwards.
	err := ns.WithNetNSPath("/proc/self/ns/net", func(ns.NetNS) error {
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			return err
		}

		return unix.Mount("/proc/thread-self/ns/net", path, "", unix.MS_BIND, "")
	})
	// Not errors.Is, as Do does not wrap its errors.
	if err != nil && strings.Contains(err.Error(), unix.EPERM.Error()) {
		t.Skipf("cannot create a network namespace: %v", err)
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Unmount(path, unix.MNT_DETACH) })
}

func inNetNS(t *testing.T, path string, fn func()) {
	t.Helper()
	require.NoError(t, ns.WithNetNSPath(path, func(ns.NetNS) error {
		fn()

		return nil
	}))
}

func podSlot(t *testing.T, path string) *Slot {
	t.Helper()
	slot, err := NewExternalNetNSSlot(path, &orchestrator.SandboxRuntimeNetworkConfig{NetnsPath: path, PodIp: "192.0.2.42"},
		Config{OrchestratorInSandboxIPAddress: "192.0.2.1"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = slot.RemoveNetwork() })

	return slot
}

// netNSState describes what slots set up in the netns.
func netNSState(t *testing.T, path string) (state []string) {
	t.Helper()
	inNetNS(t, path, func() {
		if link, err := netlink.LinkByName(tapInterfaceName); err == nil {
			state = append(state, fmt.Sprintf("tap %d", link.Attrs().Index))
		}
		saved, err := exec.Command("iptables-save").Output()
		require.NoError(t, err)
		for line := range strings.Lines(string(saved)) {
			if strings.HasPrefix(line, "-A") {
				state = append(state, line)
			}
		}
		conn, err := nftables.New()
		require.NoError(t, err)
		tables, err := conn.ListTablesOfFamily(nftables.TableFamilyINet)
		require.NoError(t, err)
		for _, table := range tables {
			state = append(state, "table "+table.Name)
		}
	})

	return state
}

func TestExternalNetNS_CreateAndRemove(t *testing.T) { //nolint:paralleltest // nftables.Conn.AddSet bumps a package-global set ID without locking
	path := podNetNS(t)
	slot := podSlot(t, path)

	for range 2 {
		require.NoError(t, slot.CreateNetwork(t.Context()))
		assert.Len(t, netNSState(t, path), 6, "tap, four rules and firewall table")
		require.NoError(t, slot.RemoveNetwork())
		assert.Empty(t, netNSState(t, path))
	}
}

func TestExternalNetNS_CreateLeavesAForeignTapAlone(t *testing.T) { //nolint:paralleltest // see above
	path := podNetNS(t)
	inNetNS(t, path, func() {
		require.NoError(t, netlink.LinkAdd(&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: tapInterfaceName}, Mode: netlink.TUNTAP_MODE_TAP}))
	})
	before := netNSState(t, path)
	require.Len(t, before, 1)

	slot := podSlot(t, path)
	require.Error(t, slot.CreateNetwork(t.Context()))
	require.NoError(t, slot.RemoveNetwork())
	assert.Equal(t, before, netNSState(t, path))
}

// The kernel refuses the firewall, which comes last: the sandbox must not start without it, and nothing may stay behind.
func TestExternalNetNS_CreateRollsBackWithoutFirewall(t *testing.T) { //nolint:paralleltest // see above
	path := podNetNS(t)
	table := &nftables.Table{Name: tableName, Family: nftables.TableFamilyINet}
	change := func(buffer func(conn *nftables.Conn)) {
		inNetNS(t, path, func() {
			conn, err := nftables.New()
			require.NoError(t, err)
			buffer(conn)
			require.NoError(t, conn.Flush())
		})
	}
	// A chain without a hook cannot be given one.
	change(func(conn *nftables.Conn) {
		conn.AddTable(table)
		conn.AddChain(&nftables.Chain{Name: "PREROUTE_FILTER", Table: table})
	})
	before := netNSState(t, path)
	require.Len(t, before, 1)

	require.ErrorContains(t, podSlot(t, path).CreateNetwork(t.Context()), "firewall")
	assert.Equal(t, before, netNSState(t, path))

	change(func(conn *nftables.Conn) { conn.DelTable(table) })
	require.NoError(t, podSlot(t, path).CreateNetwork(t.Context()))
}

// The CRI shim creates the sandbox of a pod again while the orchestrator still stops the old one.
func TestExternalNetNS_RemoveAfterThePathNamesAnotherNetNS(t *testing.T) { //nolint:paralleltest // see above
	path := podNetNS(t)
	old := podSlot(t, path)
	require.NoError(t, old.CreateNetwork(t.Context()))
	external := old.external
	require.NoError(t, unix.Unmount(path, unix.MNT_DETACH))
	mountNetNS(t, path)
	require.NoError(t, podSlot(t, path).CreateNetwork(t.Context()))
	before := netNSState(t, path)

	require.NoError(t, old.RemoveNetwork())
	assert.Equal(t, before, netNSState(t, path))
	assert.False(t, external.ns.IsOpen(), "the slot keeps the netns alive")
}
