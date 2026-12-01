//go:build linux

package nbd

import (
	"os"
	"sync"

	"github.com/mdlayher/genetlink"
)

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
