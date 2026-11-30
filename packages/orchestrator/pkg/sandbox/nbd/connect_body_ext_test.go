//go:build linux

package nbd

import (
	"testing"
	"time"

	"github.com/Merovius/nbd/nbdnl"
	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/require"
)

// The NBD_CMD_CONNECT request of E2B_NBD_CONNECT_OWN_CONN carries what the
// kernel ABI (include/uapi/linux/nbd-netlink.h) expects, as nbdnl.Connect
// sends it: an index, the size, every socket as an item holding one
// descriptor, the flags, and the options the path sets.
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

	// Any index is left to the kernel.
	body, err = connectBody(nbdnl.IndexAny, []uint32{11}, 1<<20, 0, 0)
	require.NoError(t, err)
	d, err = netlink.NewAttributeDecoder(body)
	require.NoError(t, err)
	for d.Next() {
		require.NotEqual(t, uint16(attrIndex), d.Type(), "no index for any")
	}
}
