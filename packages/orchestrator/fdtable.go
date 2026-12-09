package main

import (
	"golang.org/x/sys/unix"
)

// fdTableSlots is how many descriptor slots presizeFDTable reserves (capped by RLIMIT_NOFILE).
const fdTableSlots = 65536

// presizeFDTable grows the process fd table once, at startup. The kernel grows the table on demand by
// doubling it, and since every thread shares the table it waits for an RCU grace period on each growth
// while all other threads that need a new descriptor (open, socket, pipe, accept) block. A burst of
// sandbox creations opens thousands of descriptors and would stall the whole orchestrator on every
// doubling. The table never shrinks, so one growth here removes those stalls. It returns the slot count
// it asked for.
func presizeFDTable() (int, error) {
	n := fdTableSlots
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &rl); err == nil && rl.Cur < uint64(n) {
		n = int(rl.Cur)
	}

	fd, err := unix.FcntlInt(uintptr(unix.Stderr), unix.F_DUPFD_CLOEXEC, n-1)
	if err != nil {
		return n, err
	}

	return n, unix.Close(fd)
}
