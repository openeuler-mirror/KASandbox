//go:build linux

package network

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

type fakeNotExistError struct {
	notExist bool
}

func (e fakeNotExistError) Error() string {
	return "fake iptables error"
}

func (e fakeNotExistError) IsNotExist() bool {
	return e.notExist
}

func TestIgnoreExpectedAbsentHandlesWrappedAndJoinedErrors(t *testing.T) {
	t.Parallel()

	wrapped := fmt.Errorf("wrapped: %w", fakeNotExistError{notExist: true})
	joined := errors.Join(wrapped, fakeNotExistError{notExist: true})

	require.True(t, ignoreExpectedAbsent(joined, isIPTablesNotExist))
	require.False(t, ignoreExpectedAbsent(errors.Join(joined, errors.New("boom")), isIPTablesNotExist))
	require.False(t, ignoreExpectedAbsent(fakeNotExistError{notExist: false}, isIPTablesNotExist))
}

func TestExpectedAbsentClassifiers(t *testing.T) {
	t.Parallel()

	require.True(t, isRouteNotExist(fmt.Errorf("route delete failed: %w", unix.ESRCH)))
	require.False(t, isRouteNotExist(unix.EPERM))

	require.True(t, isLinkNotExist(fmt.Errorf("link delete failed: %w", unix.ENODEV)))
	require.False(t, isLinkNotExist(unix.EPERM))

	require.True(t, isNamespaceNotExist(&os.PathError{Op: "remove", Path: "/var/run/netns/missing", Err: unix.ENOENT}))
	require.False(t, isNamespaceNotExist(unix.EPERM))
}

// inNewNetNS runs fn in a throwaway network namespace and switches back to
// the original namespace afterwards.
func inNewNetNS(t *testing.T, fn func()) {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	runtime.LockOSThread()

	origin, err := netns.Get()
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatalf("netns.Get: %v", err)
	}
	defer origin.Close()

	created, err := netns.New()
	if err != nil {
		runtime.UnlockOSThread()
		// root in a container often lacks CAP_SYS_ADMIN to create one
		t.Skipf("cannot create a network namespace: %v", err)
	}
	defer created.Close()

	defer func() {
		if err := netns.Set(origin); err != nil {
			// The thread stays in the throwaway namespace: keep it locked so
			// the runtime discards it when the goroutine ends.
			t.Errorf("restore netns: %v", err)

			return
		}

		runtime.UnlockOSThread()
	}()

	fn()
}

func TestEnableNamespaceIPv4Forwarding(t *testing.T) {
	inNewNetNS(t, func() {
		const path = "/proc/sys/net/ipv4/ip_forward"

		if err := os.WriteFile(path, []byte("0"), 0o644); err != nil {
			// The test condition cannot be set up (e.g. /proc/sys mounted read-only).
			t.Skipf("cannot disable forwarding for the test: %v", err)
		}

		if err := enableNamespaceIPv4Forwarding(); err != nil {
			t.Fatalf("enableNamespaceIPv4Forwarding: %v", err)
		}

		value, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}

		if got := strings.TrimSpace(string(value)); got != "1" {
			t.Fatalf("%s = %q, want 1", path, got)
		}

		// Already on: returns without writing.
		if err := enableNamespaceIPv4Forwarding(); err != nil {
			t.Fatalf("enableNamespaceIPv4Forwarding with forwarding already on: %v", err)
		}
	})
}

func TestDeleteIncompleteNeighbor(t *testing.T) {
	inNewNetNS(t, func() {
		const linkName = "tap0"

		guestIP := net.ParseIP("169.254.0.21")

		err := netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: linkName}, PeerName: linkName + "p"})
		if err != nil {
			t.Fatalf("add link: %v", err)
		}

		link, err := netlink.LinkByName(linkName)
		if err != nil {
			t.Fatalf("find link: %v", err)
		}

		for _, tc := range []struct {
			state int
			mac   net.HardwareAddr
			want  int
		}{
			{state: netlink.NUD_INCOMPLETE, want: 0},
			{state: netlink.NUD_REACHABLE, mac: net.HardwareAddr{0x02, 0xfc, 0x00, 0x00, 0x00, 0x05}, want: 1},
		} {
			err = netlink.NeighAdd(&netlink.Neigh{
				LinkIndex:    link.Attrs().Index,
				Family:       netlink.FAMILY_V4,
				State:        tc.state,
				IP:           guestIP,
				HardwareAddr: tc.mac,
			})
			if err != nil {
				t.Fatalf("add neighbor in state %#x: %v", tc.state, err)
			}

			if err := deleteIncompleteNeighbor(linkName, guestIP); err != nil {
				t.Fatalf("deleteIncompleteNeighbor in state %#x: %v", tc.state, err)
			}

			neighs, err := netlink.NeighList(link.Attrs().Index, netlink.FAMILY_V4)
			if err != nil {
				t.Fatalf("list neighbors: %v", err)
			}

			if len(neighs) != tc.want {
				t.Fatalf("neighbor entries left in state %#x: %+v, want %d", tc.state, neighs, tc.want)
			}
		}

		if err := deleteIncompleteNeighbor("missing0", guestIP); err == nil {
			t.Fatal("deleteIncompleteNeighbor on a missing link returned nil")
		}
	})
}
