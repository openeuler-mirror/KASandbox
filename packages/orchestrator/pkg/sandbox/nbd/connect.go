package nbd

import (
	"os"
	"sync"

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

// connectNetlink is nbdnl.Connect for the device idx. The kernel connects that very device or fails, so the index in
// its reply is idx and is not read.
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
	_, err = c.Execute(genetlink.Message{
		Header: genetlink.Header{Command: nbdGenlCmdConnect},
		Data:   body,
	}, family, netlink.Request)
	if err != nil {
		return 0, err
	}
	clean = true

	return idx, nil
}

// connectBody encodes the NBD_CMD_CONNECT attributes as nbdnl.Connect does for a given index.
func connectBody(idx uint32, fds []uint32, size uint64, cf nbdnl.ClientFlags, sf nbdnl.ServerFlags, opts ...nbdnl.ConnectOption) ([]byte, error) {
	e := netlink.NewAttributeEncoder()
	e.Uint32(nbdGenlAttrIndex, idx)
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

// connectConnPool keeps the connection of a finished connect for the next one: closing a netlink socket waits
// for the netlink table lock, behind every broadcast in progress.
var connectConnPool = os.Getenv("E2B_NBD_CONNECT_CONN_POOL") == "1"

const genlPoolMax = 256

var genlPool struct {
	mu   sync.Mutex
	idle []*genetlink.Conn
}

func getGenlConn() (*genetlink.Conn, error) {
	if connectConnPool {
		genlPool.mu.Lock()
		if n := len(genlPool.idle); n > 0 {
			c := genlPool.idle[n-1]
			genlPool.idle = genlPool.idle[:n-1]
			genlPool.mu.Unlock()

			return c, nil
		}
		genlPool.mu.Unlock()
	}

	return genetlink.Dial(nil)
}

// putGenlConn pools c only when clean: its request got its reply, so nothing is left queued on the socket.
func putGenlConn(c *genetlink.Conn, clean bool) {
	if !connectConnPool {
		c.Close()

		return
	}
	if clean {
		genlPool.mu.Lock()
		if len(genlPool.idle) < genlPoolMax {
			genlPool.idle = append(genlPool.idle, c)
			genlPool.mu.Unlock()

			return
		}
		genlPool.mu.Unlock()
	}
	go c.Close()
}
