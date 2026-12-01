//go:build linux

package nbd

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// E2B_NBD_SOCK_SNDBUF=N sets the send buffer of the socket end handed to the
// kernel to N bytes (the kernel doubles it) before the NBD connect, with
// SO_SNDBUFFORCE, or SO_SNDBUF capped at net.core.wmem_max where that is
// refused. Unset, or not a positive number, leaves the system default.
//
// The kernel sends each request, payload included, from the thread that
// submitted the I/O: for the writeback of a guest disk flush that is a
// Firecracker thread. A Unix stream send waits once the bytes the receiver has
// not read yet reach the sender's buffer, 224 KiB by default on Kunpeng 950,
// which a single 128 KiB write nearly fills, so the guest flush waits for the
// orchestrator to drain the socket. A signal that reaches the sender during
// that wait - a stop sends SIGTERM to Firecracker - interrupts the send
// halfway: the nbd driver of the 6.6.0-132 kernel then requeues the request,
// which can be dispatched again under another tag while the header already on
// the socket carries the old one, so the reply matches no request ("Double
// reply on req"), the connection is declared dead, and the requests still in
// flight wait for the dead-connection timeout. A larger buffer takes the
// whole request at once in the common case and shrinks that window; it does
// not raise the memory in use, which stays bounded by the requests in flight.
var nbdSockSndbuf = func() int {
	n, err := strconv.Atoi(os.Getenv("E2B_NBD_SOCK_SNDBUF"))
	if err != nil || n <= 0 {
		return 0
	}

	return n
}()

// tuneKernelSocket applies E2B_NBD_SOCK_SNDBUF to fd. Failing to raise the
// buffer is not an error: the socket keeps working with the default.
func tuneKernelSocket(fd int) {
	if nbdSockSndbuf <= 0 {
		return
	}

	if unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUFFORCE, nbdSockSndbuf) == nil {
		return
	}

	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, nbdSockSndbuf)
}
