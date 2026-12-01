package nbd

import (
	"errors"
	"os"

	"github.com/Merovius/nbd/nbdnl"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
)

// connectOwnConn opens a genetlink connection per connect; nbdnl's shared one serializes them in Execute.
var connectOwnConn = os.Getenv("E2B_NBD_CONNECT_OWN_CONN") == "1"

// nbd genetlink numbers of include/uapi/linux/nbd-netlink.h, as in nbdnl.
const (
	nbdGenlCmdConnect      = 1
	nbdGenlAttrSizeBytes   = 2
	nbdGenlAttrServerFlags = 5
	nbdGenlAttrClientFlags = 6
	nbdGenlAttrSockets     = 7
	nbdGenlSockItem        = 1
	nbdGenlSockFD          = 1
)

// connectNetlink has the same parameters and semantics as nbdnl.Connect.
func connectNetlink(idx uint32, socks []*os.File, size uint64, cf nbdnl.ClientFlags, sf nbdnl.ServerFlags, opts ...nbdnl.ConnectOption) (uint32, error) {
	if !connectOwnConn {
		return nbdnl.Connect(idx, socks, size, cf, sf, opts...)
	}
	c, err := getGenlConn()
	if err != nil {
		return 0, err
	}
	clean := false
	defer func() { putGenlConn(c, clean) }()
	family, err := nbdFamilyID(c)
	if err != nil {
		return 0, err
	}
	fds := make([]uint32, len(socks))
	for i, s := range socks {
		fds[i] = uint32(s.Fd())
	}
	body, err := connectBody(idx, fds, size, cf, sf, opts...)
	if err != nil {
		return 0, err
	}
	msgs, err := c.Execute(genetlink.Message{
		Header: genetlink.Header{Command: nbdGenlCmdConnect},
		Data:   body,
	}, family, netlink.Request)
	if err != nil {
		return 0, err
	}
	clean = true
	for _, m := range msgs {
		d, err := netlink.NewAttributeDecoder(m.Data)
		if err != nil {
			return 0, err
		}
		for d.Next() {
			if d.Type() == nbdGenlAttrIndex {
				idx = d.Uint32()
			}
		}
		if err := d.Err(); err != nil {
			return 0, err
		}
	}
	if idx == nbdnl.IndexAny {
		return 0, errors.New("no index returned by kernel")
	}

	return idx, nil
}

// connectBody encodes the NBD_CMD_CONNECT attributes as nbdnl.Connect does.
func connectBody(idx uint32, fds []uint32, size uint64, cf nbdnl.ClientFlags, sf nbdnl.ServerFlags, opts ...nbdnl.ConnectOption) ([]byte, error) {
	e := netlink.NewAttributeEncoder()
	if idx != nbdnl.IndexAny {
		e.Uint32(nbdGenlAttrIndex, idx)
	}
	e.Uint64(nbdGenlAttrSizeBytes, size)
	e.Do(nbdGenlAttrSockets, func() ([]byte, error) {
		se := netlink.NewAttributeEncoder()
		for _, fd := range fds {
			se.Do(nbdGenlSockItem, func() ([]byte, error) {
				fe := netlink.NewAttributeEncoder()
				fe.Uint32(nbdGenlSockFD, fd)

				return fe.Encode()
			})
		}

		return se.Encode()
	})
	e.Uint64(nbdGenlAttrClientFlags, uint64(cf))
	e.Uint64(nbdGenlAttrServerFlags, uint64(sf))
	for _, o := range opts {
		o(e)
	}

	return e.Encode()
}
