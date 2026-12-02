//go:build linux

package network

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The namespace path is a regular file, so entering it would fail with "not a namespace".
func TestCloseFirewall_LastingConnDoesNotEnterTheNamespace(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{})
	f := useFakeNftConns(t)
	fw := newFakeFirewall(t)
	require.True(t, fw.lasting)
	notNS := filepath.Join(t.TempDir(), "cni-1234")
	require.NoError(t, os.WriteFile(notNS, nil, 0o600))
	slot := &Slot{ExternalNetNS: true, NetNSPath: notNS, Firewall: fw}
	require.NoError(t, slot.CloseFirewall())
	assert.Nil(t, slot.Firewall)
	assert.Equal(t, 1, f.deleted(0))
}

// The namespace is gone and took the table with it, so nothing is sent; the path is a temporary one, since a real
// ns-<idx> could be the namespace of a live slot.
func TestCloseFirewall_TransientConnEntersTheNamespace(t *testing.T) { //nolint:paralleltest // sets package switches; nftables.Conn.AddSet bumps a package-global set ID without locking
	setFWSwitches(t, fwSwitches{perOp: true})
	f := useFakeNftConns(t)
	fw := newFakeFirewall(t)
	require.False(t, fw.lasting)
	sent := f.sent(0)
	gone := filepath.Join(t.TempDir(), "cni-gone")
	slot := &Slot{ExternalNetNS: true, NetNSPath: gone, Firewall: fw}
	require.NoError(t, slot.CloseFirewall())
	assert.Nil(t, slot.Firewall)
	assert.Equal(t, sent, f.sent(0))
	assert.Equal(t, 1, f.opened())
}
