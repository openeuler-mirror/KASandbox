package nbd

import (
	"os"
	"sync/atomic"

	"github.com/Merovius/nbd/nbdnl"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
)

// E2B_NBD_ASYNC_TEARDOWN=1 makes the rootfs close wait only for Quiesce (write
// back, close the descriptor, stop the server) and moves the NBD disconnect and
// the device return (Teardown) to the background; pause does not wait for them.
//
// In the kernel a disconnect waits for the receive threads to exit and the
// queues to quiesce, 10 to 20 ms each; all nbdnl requests also share one
// genetlink connection and hold its lock until the reply arrives, so during
// concurrent pauses the disconnects complete one after another. The background
// disconnects use connections of their own instead and do not take the one
// Connect uses at resume.
var asyncTeardown = os.Getenv("E2B_NBD_ASYNC_TEARDOWN") == "1"

// E2B_NBD_DISCONNECT_SHARED_CONN=1 keeps the background disconnects on the
// shared nbdnl connection, completing one after another. When the nbd module
// declares parallel_ops, disconnects entering the kernel together contend with
// the Firecracker exits of the same moment; the Connect at resume opens its own
// connection (E2B_NBD_CONNECT_OWN_CONN) and does not queue behind them.
var disconnectSharedConn = os.Getenv("E2B_NBD_DISCONNECT_SHARED_CONN") == "1"

// E2B_NBD_SKIP_FLUSHBUF=1 (effective only with the background teardown) makes
// the rootfs close only fsync, without BLKFLSBUF. BLKFLSBUF drops the block
// device cache only after lru_add_drain_all, which queues a work item on every
// CPU (384 on Kunpeng 950) and waits for all of them, queueing on a global lock
// during concurrent pauses. The background disconnect drops the cache before
// the device goes back to the pool: nbd_config_put calls invalidate_disk when
// the last reference goes, and while references remain no new connection can
// attach to the device, so nothing reads the previous sandbox's pages.
var skipFlushBuf = asyncTeardown && os.Getenv("E2B_NBD_SKIP_FLUSHBUF") == "1"

// SkipFlushBuf reports whether the rootfs close skips BLKFLSBUF.
func SkipFlushBuf() bool {
	return skipFlushBuf
}

// AsyncTeardown reports whether a rootfs close moves the disconnect to the
// background (E2B_NBD_ASYNC_TEARDOWN).
func AsyncTeardown() bool {
	return asyncTeardown
}

func disconnectNetlink(idx uint32) error {
	if !asyncTeardown || disconnectSharedConn {
		return nbdnl.Disconnect(idx)
	}

	return disconnectOwnConn(idx)
}

// nbd genetlink command and attribute numbers, the same as in nbdnl
// (include/uapi/linux/nbd-netlink.h).
const (
	nbdGenlFamily        = "nbd"
	nbdGenlCmdDisconnect = 2
	nbdGenlAttrIndex     = 1
)

// nbdFamily is the nbd genetlink family ID once a lookup succeeded, 0 before.
// Generic netlink never assigns 0 to a family.
var nbdFamily atomic.Uint32

// nbdFamilyID returns the nbd genetlink family ID, looked up through c until a
// lookup succeeds. A failure, e.g. while the nbd module is not loaded yet, is
// not cached, so later disconnects retry instead of failing for good.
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

// disconnectOwnConn sends NBD_CMD_DISCONNECT over a newly opened genetlink
// connection and closes the connection once the kernel acknowledges it.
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
