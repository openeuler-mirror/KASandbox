//go:build linux

package nbd

import (
	"os"
	"sync"

	"github.com/mdlayher/genetlink"
)

// E2B_NBD_CONNECT_CONN_POOL=1 keeps the genetlink connection of a finished
// connect open for the next one (with E2B_NBD_CONNECT_OWN_CONN=1) instead of
// closing it on the resume path. Off by default.
//
// Closing a netlink socket takes the netlink table lock for writing
// (netlink_remove -> netlink_table_grab), and the writer waits until no
// netlink broadcast is in progress on any CPU; new broadcasts keep entering
// while it waits. When many sandboxes release their network slots at once,
// their rtnetlink notifications overlap without a gap, and on Kunpeng 950 the
// close of the connection a checkpoint's resume had just used for its NBD
// connect waited about 930 ms behind them, after the device was connected.
// A pooled connection is not closed there; one beyond the idle limit, or one
// whose request failed, is closed in the background.
var connectConnPool = os.Getenv("E2B_NBD_CONNECT_CONN_POOL") == "1"

// genlPoolMax bounds the idle connections, one socket each.
const genlPoolMax = 256

var genlPool struct {
	mu   sync.Mutex
	idle []*genetlink.Conn
}

// getGenlConn returns an idle pooled connection, or a new one.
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

// putGenlConn takes c back after a request. clean means the request got its
// reply, so nothing is left queued on the socket; any other connection is
// closed, in the background when the pool is on.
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
