//go:build linux

package nbd

import (
	"testing"
	"time"

	"github.com/Merovius/nbd/nbdnl"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConnectBody(t *testing.T) {
	t.Parallel()
	// The numbers of the uapi header.
	const (
		attrIndex          = 1
		attrSizeBytes      = 2
		attrBlockSizeBytes = 3
		attrTimeout        = 4
		attrServerFlags    = 5
		attrClientFlags    = 6
		attrSockets        = 7
		attrDeadConnTimout = 8
		sockItem           = 1
		sockFD             = 1
	)
	require.Equal(t, attrIndex, nbdGenlAttrIndex)
	require.Equal(t, attrSizeBytes, nbdGenlAttrSizeBytes)
	require.Equal(t, attrServerFlags, nbdGenlAttrServerFlags)
	require.Equal(t, attrClientFlags, nbdGenlAttrClientFlags)
	require.Equal(t, attrSockets, nbdGenlAttrSockets)
	require.Equal(t, sockItem, nbdGenlSockItem)
	require.Equal(t, sockFD, nbdGenlSockFD)
	body, err := connectBody(7, []uint32{11, 12, 13}, 4<<30, nbdnl.ClientFlags(3), nbdnl.ServerFlags(1),
		nbdnl.WithBlockSize(4096), nbdnl.WithTimeout(30*time.Second), nbdnl.WithDeadconnTimeout(10*time.Second))
	require.NoError(t, err)
	got := map[uint16]uint64{}
	var fds []uint32
	d, err := netlink.NewAttributeDecoder(body)
	require.NoError(t, err)
	for d.Next() {
		switch d.Type() {
		case attrIndex:
			got[d.Type()] = uint64(d.Uint32())
		case attrSockets:
			d.Nested(func(items *netlink.AttributeDecoder) error {
				for items.Next() {
					require.Equal(t, uint16(sockItem), items.Type())
					items.Nested(func(fd *netlink.AttributeDecoder) error {
						for fd.Next() {
							require.Equal(t, uint16(sockFD), fd.Type())
							fds = append(fds, fd.Uint32())
						}

						return nil
					})
				}

				return nil
			})
		default:
			got[d.Type()] = d.Uint64()
		}
	}
	require.NoError(t, d.Err())
	require.Equal(t, []uint32{11, 12, 13}, fds)
	require.Equal(t, uint64(7), got[attrIndex])
	require.Equal(t, uint64(4<<30), got[attrSizeBytes])
	require.Equal(t, uint64(3), got[attrClientFlags])
	require.Equal(t, uint64(1), got[attrServerFlags])
	require.Equal(t, uint64(4096), got[attrBlockSizeBytes])
	require.Equal(t, uint64(30), got[attrTimeout])
	require.Equal(t, uint64(10), got[attrDeadConnTimout])
}

func withConnPool(t *testing.T, on bool) {
	t.Helper()
	old := connectConnPool
	connectConnPool = on
	t.Cleanup(func() {
		connectConnPool = old
		genlPool.mu.Lock()
		idle := genlPool.idle
		genlPool.idle = nil
		genlPool.mu.Unlock()
		for _, c := range idle {
			c.Close()
		}
	})
}

func idleConns() int {
	genlPool.mu.Lock()
	defer genlPool.mu.Unlock()

	return len(genlPool.idle)
}

func TestGenlConnPoolOffCloses(t *testing.T) { //nolint:paralleltest // sets connectConnPool
	withConnPool(t, false)
	c, err := getGenlConn()
	require.NoError(t, err)
	putGenlConn(c, true)
	assert.Equal(t, 0, idleConns())
}

func TestGenlConnPoolReuses(t *testing.T) { //nolint:paralleltest // sets connectConnPool
	withConnPool(t, true)
	c, err := getGenlConn()
	require.NoError(t, err)
	putGenlConn(c, true)
	require.Equal(t, 1, idleConns())
	again, err := getGenlConn()
	require.NoError(t, err)
	assert.Same(t, c, again)
	assert.Equal(t, 0, idleConns())
	_, err = again.GetFamily("nlctrl")
	require.NoError(t, err)
	putGenlConn(again, false)
	assert.Equal(t, 0, idleConns(), "an unclean conn is not pooled")
}

func TestGenlConnPoolBounded(t *testing.T) { //nolint:paralleltest // sets connectConnPool
	withConnPool(t, true)
	conns := make([]*genetlink.Conn, 0, genlPoolMax+2)
	for range genlPoolMax + 2 {
		c, err := genetlink.Dial(nil)
		require.NoError(t, err)
		conns = append(conns, c)
	}
	for _, c := range conns {
		putGenlConn(c, true)
	}
	assert.Equal(t, genlPoolMax, idleConns())
}
