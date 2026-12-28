//go:build linux

package vmm

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
)

// AwaitExit parks in the network poller until the child pid has exited, leaving it unreaped so that the caller's Wait
// collects its status; a blocking waitid for the whole life of the VM would keep its P until sysmon takes it back, up to
// 10 ms later. It returns at once if the pidfd cannot be polled.
func AwaitExit(pid int) {
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		fallback.Note(nil, "vmm.exit_netpoll", fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return
	}
	// A non-blocking descriptor makes os.NewFile register it with the poller.
	f := os.NewFile(uintptr(fd), "vmm-pidfd")
	defer f.Close()
	rc, err := f.SyscallConn()
	if err != nil {
		fallback.Note(nil, "vmm.exit_netpoll", "poller") //nolint:staticcheck // no ctx here

		return
	}
	// Read parks while the function reports false, until the pidfd turns readable at the exit.
	_ = rc.Read(func(fd uintptr) bool {
		return pidfdExited(int(fd))
	})
}

// pidfdExited reports whether the process behind pidfd has exited, without reaping or blocking. EINTR is retried,
// since the edge-triggered poller would not report the exit again; any other error leaves it to the blocking wait.
func pidfdExited(pidfd int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PIDFD, pidfd, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return true
		}

		// With WNOHANG and nothing to report the kernel leaves info zeroed.
		return info.Signo != 0
	}
}
