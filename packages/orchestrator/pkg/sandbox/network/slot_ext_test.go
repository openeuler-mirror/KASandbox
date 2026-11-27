//go:build linux

package network

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/nftables"
	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// With the lasting socket opened in the slot namespace CloseFirewall must
// delete the table and close the socket even when the namespace cannot be
// entered. The namespace path is a regular file, so entering it would fail
// with "not a namespace"; the firewall talks to an nftables test dial.
func TestCloseFirewall_LastingConnDoesNotEnterTheNamespace(t *testing.T) { //nolint:paralleltest // nftables.Conn.AddSet bumps a package-global set ID without locking
	deletes := 0
	conn, err := nftables.New(nftables.WithTestDial(func(req []netlink.Message) ([]netlink.Message, error) {
		for _, msg := range req {
			if msg.Header.Type == netlink.HeaderType(unix.NFNL_SUBSYS_NFTABLES<<8|unix.NFT_MSG_DELTABLE) {
				deletes++
			}
		}

		return req, nil
	}))
	require.NoError(t, err)

	fw := newTestFirewall(t, conn, true)
	fw.lasting = true
	require.NoError(t, conn.Flush())

	notNS := filepath.Join(t.TempDir(), "cni-1234")
	require.NoError(t, os.WriteFile(notNS, nil, 0o600))

	slot := &Slot{ExternalNetNS: true, NetNSPath: notNS, Firewall: fw}
	require.NoError(t, slot.CloseFirewall())
	assert.Nil(t, slot.Firewall)
	assert.Equal(t, 1, deletes)
}

// A transient conn, which a failed reset of the lasting socket falls back to,
// dials in the calling thread's namespace, so CloseFirewall must delete the
// table inside the slot namespace instead of through the conn. The namespace
// is gone here and took the table with it, so nothing is sent. The path is a
// missing temporary one: a real ns-<idx> could be the namespace of a live slot.
func TestCloseFirewall_TransientConnEntersTheNamespace(t *testing.T) { //nolint:paralleltest // nftables.Conn.AddSet bumps a package-global set ID without locking
	messages := 0
	conn, err := nftables.New(nftables.WithTestDial(func(req []netlink.Message) ([]netlink.Message, error) {
		messages += len(req)

		return req, nil
	}))
	require.NoError(t, err)

	fw := newTestFirewall(t, conn, true)
	fw.lasting = false
	require.NoError(t, conn.Flush())
	messages = 0

	gone := filepath.Join(t.TempDir(), "cni-gone")

	slot := &Slot{ExternalNetNS: true, NetNSPath: gone, Firewall: fw}
	require.NoError(t, slot.CloseFirewall())
	assert.Nil(t, slot.Firewall)
	assert.Zero(t, messages)
}
