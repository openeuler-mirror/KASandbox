//go:build linux

package fc

import (
	"os"

	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
)

// E2B_FC_EXIT_NETPOLL=1 waits for Firecracker to exit in the runtime's
// network poller before reaping it. The plain wait (os.Process.Wait, a
// blocking waitid on the pidfd) enters a system call that lasts as long as
// the VM runs, and the goroutine's P stays with it until sysmon takes it
// back: sysmon leaves a P in a system call alone for up to 10 ms while
// another P is idle or a thread is spinning. At 100 concurrent resumes each
// Firecracker start parks one more waiter there, and gt1128 saw these waits
// hold 24 of the 64 Ps for about 10 ms right when the starts' FC API calls
// needed them. With the switch the waiter parks on a non-blocking pidfd
// instead, holding no P and no thread, and reaps only once the process has
// exited, so the reaping wait returns at once. Off by default.
var exitNetpoll = os.Getenv("E2B_FC_EXIT_NETPOLL") == "1"

// awaitExitNetpoll returns once process pid has exited, leaving it unreaped,
// or at once when its pidfd cannot be opened or polled (a kernel without
// PIDFD_NONBLOCK, say); the caller's wait then blocks as without the switch.
// pid must be an unreaped child of this process, so it cannot be reused
// before the caller reaps it.
func awaitExitNetpoll(pid int) {
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		fallback.Note(nil, "fc.exit_netpoll", fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return
	}
	// A non-blocking descriptor makes os.NewFile register it with the poller.
	f := os.NewFile(uintptr(fd), "fc-pidfd")
	defer f.Close()

	rc, err := f.SyscallConn()
	if err != nil {
		fallback.Note(nil, "fc.exit_netpoll", "poller") //nolint:staticcheck // no ctx here

		return
	}
	// Read calls the function, and while it reports false parks until the
	// pidfd turns readable, which it does when the process exits.
	_ = rc.Read(func(fd uintptr) bool {
		return pidfdExited(int(fd))
	})
}

// pidfdExited reports whether the process behind pidfd has exited, without
// reaping it (WNOWAIT) and without blocking (WNOHANG). An interrupted call is
// retried here: reporting false would park the waiter again, and the poller
// is edge triggered, so an exit it had already reported would never wake it.
// Any other error reports true, so the caller goes on to the blocking wait,
// which reports it.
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
