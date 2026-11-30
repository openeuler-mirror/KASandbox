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

// populateCopyGo faults in the pages of dst for writing and copies src into
// it in chunks, so a goroutine copying a large range can still be preempted
// between chunks.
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

// copyFaultSafe copies src into dst in chunks and returns a memory fault in the
// copy as EFAULT, like populateSourceForRead, instead of letting it end the
// process. The check before the copy does not keep the pages in memory: a
// clean page of a cache file found resident can be reclaimed before the copy
// reaches it, and reading it back can then fail on a disk error or find the
// file truncated. A faulted copy may have written part of dst.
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

// populateSourceForRead makes sure the pages of src can be read before they are
// copied. src is often a mapping of a cache file, where a read error or a
// hardware poisoned page raises SIGBUS in the copy. Pages already in memory
// need no read; for the others MADV_POPULATE_READ reports the condition as an
// error instead, returned here as EFAULT so callers fall back to their
// fault-safe read path, the way UFFDIO_COPY reports a bad source. A range that
// cannot be read at all, such as a retired mirror, is reported the same way.
// A page can still go bad between the check and the copy, which copyFaultSafe
// recovers. Kernels older than 5.14 do not know the advice; the copy then runs
// unchecked as before.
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

	// mincore only looks the pages up under the mmap lock of the process,
	// while MADV_POPULATE_READ holds it while it faults every page in; the
	// mmap calls of the other resuming sandboxes queue behind that. The copy
	// then faults resident pages in under the VMA lock, as without the check.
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
		// On a kernel that knows the advice, EINVAL means a range that
		// cannot be read, such as one mapped PROT_NONE.
		return unix.EFAULT
	}
}

// populateReadKnown reports whether the kernel knows MADV_POPULATE_READ, which
// came with 5.14.
var populateReadKnown = sync.OnceValue(func() bool {
	buf, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_READ, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		return false
	}
	defer unix.Munmap(buf)

	if err := unix.Madvise(buf, unix.MADV_POPULATE_READ); err != nil {
		// Page fills then copy without checking the source first.
		fallback.Note(nil, "block.populate", fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return false
	}

	return true
})

// resident reports whether all pages of [addr, addr+length) are in memory.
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

// sourceCannotFault reports whether src lies in memory that a read cannot
// fault on: the shared zero huge page on the Go heap, or a buffer of the
// per-node template mirror, anonymous memory written in full before it is
// published. Skipping the populate there keeps MADV_POPULATE_READ, which holds
// the mmap lock of the whole process, off most page fills of sandboxes created
// from the mirrored template.
func sourceCannotFault(src []byte) bool {
	return within(src, header.EmptyHugePage) || mirrorHolds(src)
}

// within reports whether p lies entirely in buf.
func within(p, buf []byte) bool {
	if len(p) == 0 || len(buf) == 0 {
		return false
	}
	start, base := uintptr(unsafe.Pointer(&p[0])), uintptr(unsafe.Pointer(&buf[0]))

	return start >= base && start+uintptr(len(p)) <= base+uintptr(len(buf))
}
