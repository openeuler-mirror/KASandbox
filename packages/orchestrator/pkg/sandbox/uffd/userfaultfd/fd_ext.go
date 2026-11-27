//go:build linux

package userfaultfd

/*
#include <linux/userfaultfd.h>
#include <sys/ioctl.h>

#ifndef UFFDIO_REGISTER_MODE_MINOR
#define UFFDIO_REGISTER_MODE_MINOR ((__u64)1 << 2)
#endif

#ifndef UFFDIO_CONTINUE
struct uffdio_continue {
	struct uffdio_range range;
	__u64 mode;
	__s64 mapped;
};
#define UFFDIO_CONTINUE _IOWR(UFFDIO, 0x07, struct uffdio_continue)
#endif
*/
import "C"

import (
	"syscall"
	"unsafe"
)

const (
	UFFDIO_REGISTER_MODE_MINOR = C.UFFDIO_REGISTER_MODE_MINOR
	UFFDIO_CONTINUE            = C.UFFDIO_CONTINUE
)

type UffdioContinue = C.struct_uffdio_continue

// cont maps the page that is already in the page cache of the shared guest
// memory. The mode bits match UFFDIO_COPY's, so DONTWAKE carries over.
func (f Fd) cont(addr, pagesize uintptr, mode CULong) error {
	cont := UffdioContinue{
		_range: newUffdioRange(CULong(addr)&^CULong(pagesize-1), CULong(pagesize)),
		mode:   mode & UFFDIO_COPY_MODE_DONTWAKE,
	}

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f), UFFDIO_CONTINUE, uintptr(unsafe.Pointer(&cont))); errno != 0 {
		return errno
	}

	return classifyCopyResult(int64(cont.mapped), int64(pagesize))
}
