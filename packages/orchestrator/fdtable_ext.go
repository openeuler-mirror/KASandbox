//go:build linux

package main

import (
	"fmt"
	"log"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// E2B_FD_TABLE_PREGROW=N grows the orchestrator's file descriptor table to N
// slots once, at process start (default off).
//
// The kernel starts a process with a small descriptor table and doubles it
// each time a descriptor beyond the end is needed. In a multi-threaded process
// every doubling waits for a full RCU grace period while holding the table's
// resize lock, so every thread of the process that allocates a descriptor at
// that moment waits as well. After a restart the orchestrator's table grows
// from 128 to a few thousand slots during the first concurrent batch (sockets,
// memfds, uffds, NBD and TAP descriptors of a hundred sandboxes), and that
// batch pays for four doublings in a row. A descriptor duplicated onto slot
// N-1 and closed again leaves the table at N slots; the kernel never shrinks
// it, so the first batch finds the table already large enough. The cost is
// one grace period at start and a few tens of KiB of memory.
const fdTablePregrowEnv = "E2B_FD_TABLE_PREGROW"

// fdTablePregrowMin keeps a mistyped value from doing anything: the table
// starts at 64 slots, so a smaller target never grows it.
const fdTablePregrowMin = 64

func pregrowFDTable() {
	raw := os.Getenv(fdTablePregrowEnv)
	if raw == "" {
		return
	}

	slots, err := fdTablePregrowSlots(raw)
	if err != nil {
		log.Printf("%s ignored: %v", fdTablePregrowEnv, err)

		return
	}

	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err == nil && uint64(slots) > limit.Cur {
		slots = int(limit.Cur)
	}

	if err := growFDTable(slots); err != nil {
		log.Printf("%s=%d: growing the descriptor table failed, it grows on demand as before: %v", fdTablePregrowEnv, slots, err)

		return
	}

	log.Printf("%s: descriptor table grown to hold %d descriptors", fdTablePregrowEnv, slots)
}

func fdTablePregrowSlots(raw string) (int, error) {
	slots, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("not a number: %q", raw)
	}

	if slots < fdTablePregrowMin {
		return 0, fmt.Errorf("%d is below %d", slots, fdTablePregrowMin)
	}

	return slots, nil
}

// growFDTable makes descriptor slots-1 exist for a moment, so the table holds
// at least slots descriptors afterwards. It leaves the table alone when
// descriptor slots-1 is already open: dup3 would close that descriptor first,
// and whoever owns it would lose it without notice.
func growFDTable(slots int) error {
	src, err := unix.Open("/dev/null", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /dev/null: %w", err)
	}
	defer unix.Close(src)

	high := slots - 1
	if high <= src {
		return nil
	}

	if _, err := unix.FcntlInt(uintptr(high), unix.F_GETFD, 0); err == nil {
		return fmt.Errorf("descriptor %d is already open", high)
	}

	if err := unix.Dup3(src, high, unix.O_CLOEXEC); err != nil {
		return fmt.Errorf("dup3 to %d: %w", high, err)
	}

	return unix.Close(high)
}
