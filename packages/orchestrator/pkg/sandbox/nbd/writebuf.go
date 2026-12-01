//go:build linux

package nbd

import (
	"os"
)

// E2B_NBD_WRITE_BUF_POOL=1 serves the payloads of NBD writes up to 1 MiB from
// resident buffers that are reused, and touches every page of the dispatch
// read buffer before the first read into it.
//
// Without it each NBD write allocates a fresh slice of the request length and
// reads the rest of the payload from the socket into it. A fresh large slice
// is usually not resident yet, so the kernel's copy into it faults, and a
// fault taken in kernel mode does not use the per-VMA lock: it takes the
// process-wide mmap_lock for read and queues behind every mmap and munmap of
// the other sandboxes. Growing the heap for those slices maps memory, which
// takes the lock for write. On Kunpeng 950 about 4900 of the mmap_lock waits
// of a 100-concurrency snapshot run were such socket receive faults, on the
// NBD write path that the guest disk flush of a snapshot waits for.
//
// A new buffer is touched page by page in user mode, where the fault takes
// only the VMA lock. Idle buffers are kept on bounded free lists rather than
// in a sync.Pool, which a GC empties, so that they stay resident.
var writeBufPool = os.Getenv("E2B_NBD_WRITE_BUF_POOL") == "1"

const (
	writeBufMinShift = 12 // 4 KiB
	writeBufMaxShift = 20 // 1 MiB; larger payloads are allocated as before
	// writeBufClassBytes caps the idle memory kept per size class.
	writeBufClassBytes = 64 << 20
	writeBufPageSize   = 4096
)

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

func prefault(b []byte) {
	for i := 0; i < len(b); i += writeBufPageSize {
		b[i] = 0
	}
}

// getWriteBuf returns an n-byte buffer for an NBD write payload. With the
// switch off, or above 1 MiB, it is a fresh slice as before. The contents are
// not zeroed: the caller overwrites all n bytes before using them.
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

// putWriteBuf hands a buffer from getWriteBuf back once nothing uses it any
// more. Buffers that are not one of the pool's sizes, or that do not fit on
// the free list, are left to the GC.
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
