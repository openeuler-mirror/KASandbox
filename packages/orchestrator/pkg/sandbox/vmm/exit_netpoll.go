//go:build linux

package vmm

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
)

// exitNetpoll (E2B_VMM_EXIT_NETPOLL) parks the exit waiter in the network poller instead of a blocking waitid.
var exitNetpoll = env.SwitchOn("E2B_VMM_EXIT_NETPOLL")

// SetExitNetpollForTest overrides the exitNetpoll toggle for tests and returns
// a restore function.
func SetExitNetpollForTest(enabled bool) func() {
	prev := exitNetpoll
	exitNetpoll = enabled

	return func() {
		exitNetpoll = prev
	}
}

// AwaitExitIfNetpoll parks in the network poller until pid exits when exitNetpoll is enabled.
// It leaves the process unreaped so the caller's Wait still collects its status.
func AwaitExitIfNetpoll(pid int) {
	if exitNetpoll {
		awaitExitNetpoll(pid)
	}
}

// awaitExitNetpoll returns once the child pid has exited, leaving it unreaped, or at once if its pidfd cannot be polled.
func awaitExitNetpoll(pid int) {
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
