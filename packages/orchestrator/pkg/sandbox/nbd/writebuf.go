//go:build linux

package nbd

import (
	"os"
)

// writeBufPool reuses resident NBD write payload buffers, so the socket copy into them does not fault in the kernel.
var writeBufPool = os.Getenv("E2B_NBD_WRITE_BUF_POOL") == "1"

const (
	writeBufMinShift = 12 // 4 KiB
	writeBufMaxShift = 20 // 1 MiB
	// writeBufClassBytes caps the idle memory kept per size class.
	writeBufClassBytes = 64 << 20
	writeBufPageSize   = 4096
)

// writeBufFree holds the idle buffers per class; a sync.Pool would lose them to the GC, and they must stay resident.
var writeBufFree = func() []chan []byte {
	free := make([]chan []byte, writeBufMaxShift-writeBufMinShift+1)
	for i := range free {
		free[i] = make(chan []byte, writeBufClassBytes>>(writeBufMinShift+i))
	}

	return free
}()

// writeBufClass returns the size class of an n-byte payload, 1 <= n <= 1 MiB.
func writeBufClass(n int) int {
	s := writeBufMinShift
	for 1<<s < n {
		s++
	}

	return s - writeBufMinShift
}

// prefault touches every page in user mode, where a fault takes only the VMA lock; a fault in the kernel's copy from
// the socket takes the process-wide mmap_lock.
func prefault(b []byte) {
	for i := 0; i < len(b); i += writeBufPageSize {
		b[i] = 0
	}
}

// getWriteBuf returns an n-byte payload buffer, not zeroed: the caller overwrites all n bytes before using them.
func getWriteBuf(n int) []byte {
	if !writeBufPool || n <= 0 || n > 1<<writeBufMaxShift {
		return make([]byte, n)
	}
	c := writeBufClass(n)
	select {
	case b := <-writeBufFree[c]:
		return b[:n]
	default:
	}
	b := make([]byte, 1<<(writeBufMinShift+c))
	prefault(b)

	return b[:n]
}

// putWriteBuf takes a buffer back once nothing uses it any more.
func putWriteBuf(b []byte) {
	if !writeBufPool || cap(b) < 1<<writeBufMinShift || cap(b) > 1<<writeBufMaxShift {
		return
	}
	c := writeBufClass(cap(b))
	if cap(b) != 1<<(writeBufMinShift+c) {
		return
	}
	select {
	case writeBufFree[c] <- b[:cap(b)]:
	default:
	}
}
