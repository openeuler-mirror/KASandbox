package block

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// populateCopyGo is PopulateCopy in Go, copying in chunks so the goroutine can be preempted in between.
func populateCopyGo(dst, src []byte) error {
	err := unix.Madvise(dst, unix.MADV_POPULATE_WRITE)
	for err == unix.EINTR {
		err = unix.Madvise(dst, unix.MADV_POPULATE_WRITE)
	}
	if err != nil {
		return err
	}
	n := min(len(dst), len(src))
	if err := populateSourceForRead(src[:n]); err != nil {
		return err
	}

	return copyFaultSafe(dst[:n], src[:n])
}

// copyFaultSafe returns a memory fault in the copy as EFAULT instead of ending the process: a resident page of a
// cache file can be reclaimed after the check and fail to read back. A faulted copy may have written part of dst.
func copyFaultSafe(dst, src []byte) error {
	if len(src) == 0 {
		return nil
	}
	err := RunFaultSafe(context.Background(), func() error {
		for off := 0; off < len(src); off += copyMemfdChunk {
			end := min(off+copyMemfdChunk, len(src))
			copy(dst[off:end], src[off:end])
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("%w: %w", unix.EFAULT, err)
	}

	return nil
}

// populateSourceForRead returns EFAULT for a src the copy would fault on: a read error or a poisoned page of a cache
// file raises SIGBUS in the copy, while MADV_POPULATE_READ reports it, as UFFDIO_COPY reports a bad source.
func populateSourceForRead(src []byte) error {
	if len(src) == 0 {
		return nil
	}
	if retiredMirrors.holds(src) {
		return unix.EFAULT
	}
	if sourceCannotFault(src) {
		return nil
	}
	pageSize := uintptr(os.Getpagesize())
	start := uintptr(unsafe.Pointer(&src[0]))
	aligned := start &^ (pageSize - 1)
	length := start - aligned + uintptr(len(src))
	// mincore looks the pages up under the mmap lock, while MADV_POPULATE_READ holds it while faulting each page in,
	// queueing the mmap calls of the other resuming sandboxes.
	if resident(aligned, length, pageSize) {
		runtime.KeepAlive(src)

		return nil
	}
	var errno unix.Errno
	for {
		_, _, errno = unix.Syscall(unix.SYS_MADVISE, aligned, length, unix.MADV_POPULATE_READ)
		if errno != unix.EINTR {
			break
		}
	}
	runtime.KeepAlive(src)
	switch {
	case errno == 0:
		return nil
	case errors.Is(errno, unix.EINVAL) && !populateReadKnown():
		return nil
	default:
		// A kernel that knows the advice returns EINVAL for a range that cannot be read, such as PROT_NONE.
		return unix.EFAULT
	}
}

// populateReadKnown reports whether the kernel knows MADV_POPULATE_READ (5.14); if not, the copy runs unchecked.
var populateReadKnown = sync.OnceValue(func() bool {
	buf, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_READ, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		return false
	}
	defer unix.Munmap(buf)
	if err := unix.Madvise(buf, unix.MADV_POPULATE_READ); err != nil {
		fallback.Note(nil, "block.populate", fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return false
	}

	return true
})

func resident(addr, length, pageSize uintptr) bool {
	pages := int((length + pageSize - 1) / pageSize)
	var buf [1024]byte
	vec := buf[:]
	if pages > len(vec) {
		vec = make([]byte, pages)
	}
	_, _, errno := unix.Syscall(unix.SYS_MINCORE, addr, length, uintptr(unsafe.Pointer(&vec[0])))
	if errno != 0 {
		return false
	}
	for _, v := range vec[:pages] {
		if v&1 == 0 {
			return false
		}
	}

	return true
}

// sourceCannotFault reports whether src is the shared zero huge page or the template mirror, which a read cannot
// fault on; skipping MADV_POPULATE_READ there keeps its process-wide mmap lock off most page fills.
func sourceCannotFault(src []byte) bool {
	return within(src, header.EmptyHugePage) || mirrorHolds(src)
}

func within(p, buf []byte) bool {
	if len(p) == 0 || len(buf) == 0 {
		return false
	}
	start, base := uintptr(unsafe.Pointer(&p[0])), uintptr(unsafe.Pointer(&buf[0]))

	return start >= base && start+uintptr(len(p)) <= base+uintptr(len(buf))
}
