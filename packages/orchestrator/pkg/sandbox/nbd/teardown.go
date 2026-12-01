package nbd

import (
	"os"
	"sync/atomic"

	"github.com/Merovius/nbd/nbdnl"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
)

// asyncTeardown leaves the NBD disconnect and the device return of a rootfs close to the background.
var asyncTeardown = os.Getenv("E2B_NBD_ASYNC_TEARDOWN") == "1"

// skipFlushBuf leaves BLKFLSBUF out of the rootfs close. Safe: nbd_config_put drops the device cache when the last
// reference goes, and no new connection attaches to the device before, so nothing reads the previous sandbox's pages.
var skipFlushBuf = asyncTeardown && os.Getenv("E2B_NBD_SKIP_FLUSHBUF") == "1"

// SkipFlushBuf reports whether the rootfs close skips BLKFLSBUF.
func SkipFlushBuf() bool {
	return skipFlushBuf
}

// AsyncTeardown reports whether a rootfs close moves the disconnect to the background.
func AsyncTeardown() bool {
	return asyncTeardown
}

func disconnectNetlink(idx uint32) error {
	if !asyncTeardown {
		return nbdnl.Disconnect(idx)
	}

	return disconnectOwnConn(idx)
}

// nbd genetlink numbers of include/uapi/linux/nbd-netlink.h, as in nbdnl.
const (
	nbdGenlFamily        = "nbd"
	nbdGenlCmdDisconnect = 2
	nbdGenlAttrIndex     = 1
)

// nbdFamily caches the nbd family ID; 0, which generic netlink never assigns, means not looked up yet.
var nbdFamily atomic.Uint32

// nbdFamilyID caches only a successful lookup, so disconnects before the nbd module is loaded retry later.
func nbdFamilyID(c *genetlink.Conn) (uint16, error) {
	if id := nbdFamily.Load(); id != 0 {
		return uint16(id), nil
	}
	f, err := c.GetFamily(nbdGenlFamily)
	if err != nil {
		return 0, err
	}
	nbdFamily.Store(uint32(f.ID))

	return f.ID, nil
}

func disconnectOwnConn(idx uint32) error {
	c, err := genetlink.Dial(nil)
	if err != nil {
		return err
	}
	defer c.Close()
	family, err := nbdFamilyID(c)
	if err != nil {
		return err
	}
	e := netlink.NewAttributeEncoder()
	e.Uint32(nbdGenlAttrIndex, idx)
	body, err := e.Encode()
	if err != nil {
		return err
	}
	// nbd_genl_disconnect sends no reply, so request a netlink acknowledgement.
	_, err = c.Execute(genetlink.Message{
		Header: genetlink.Header{Command: nbdGenlCmdDisconnect},
		Data:   body,
	}, family, netlink.Request|netlink.Acknowledge)

	return err
}
