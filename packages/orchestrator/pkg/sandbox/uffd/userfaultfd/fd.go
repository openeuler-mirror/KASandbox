//go:build linux

package userfaultfd

// https://docs.kernel.org/admin-guide/mm/userfaultfd.html
// https://man7.org/linux/man-pages/man2/userfaultfd.2.html
// https://github.com/torvalds/linux/blob/master/fs/userfaultfd.c
// https://github.com/loopholelabs/userfaultfd-go/blob/main/pkg/constants/cgo.go

/*
#include <sys/syscall.h>
#include <fcntl.h>
#include <linux/userfaultfd.h>
#include <sys/ioctl.h>

struct uffd_pagefault {
	__u64 flags;
	__u64 address;
	__u32 ptid;
};

#ifndef UFFD_FEATURE_WP_ASYNC
#define UFFD_FEATURE_WP_ASYNC (1 << 15)
#endif
// Linux < 5.7 uapi headers (e.g. openEuler 20.03 / 22.03, kernel 4.19) do
// not define the UFFD write-protect API (UFFDIO_WRITEPROTECT and friends,
// added in 5.7). Provide the upstream values when the headers lack them;
// newer headers skip these blocks and a kernel without the feature never
// advertises it, so this only affects compilation, not runtime behavior.
#ifndef UFFDIO_COPY_MODE_WP
#define UFFDIO_COPY_MODE_WP ((__u64)1<<1)
struct uffdio_writeprotect {
	struct uffdio_range range;
	__u64 mode;
};
#endif
#ifndef UFFDIO_WRITEPROTECT_MODE_WP
#define UFFDIO_WRITEPROTECT_MODE_WP ((__u64)1<<0)
#endif
#ifndef UFFDIO_WRITEPROTECT_MODE_DONTWAKE
#define UFFDIO_WRITEPROTECT_MODE_DONTWAKE ((__u64)1<<1)
#endif
#ifndef UFFDIO_WRITEPROTECT
#define _UFFDIO_WRITEPROTECT (0x06)
#define UFFDIO_WRITEPROTECT _IOWR(UFFDIO, _UFFDIO_WRITEPROTECT, struct uffdio_writeprotect)
#endif
#ifndef UFFD_PAGEFAULT_FLAG_WP
#define UFFD_PAGEFAULT_FLAG_WP (1<<1)
#endif
#ifndef UFFD_PAGEFAULT_FLAG_MINOR
#define UFFD_PAGEFAULT_FLAG_MINOR (1<<2)
#endif
#ifndef UFFD_FEATURE_EVENT_REMOVE
#define UFFD_FEATURE_EVENT_REMOVE (1<<3)
#endif

struct uffd_remove {
	__u64 start;
	__u64 end;
};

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
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

const (
	NR_userfaultfd = C.__NR_userfaultfd

	UFFD_API = C.UFFD_API

	UFFD_EVENT_PAGEFAULT = C.UFFD_EVENT_PAGEFAULT
	UFFD_EVENT_REMOVE    = C.UFFD_EVENT_REMOVE

	UFFDIO_REGISTER_MODE_MISSING = C.UFFDIO_REGISTER_MODE_MISSING
	UFFDIO_REGISTER_MODE_WP      = C.UFFDIO_REGISTER_MODE_WP

	UFFDIO_COPY_MODE_WP       = C.UFFDIO_COPY_MODE_WP
	UFFDIO_COPY_MODE_DONTWAKE = C.UFFDIO_COPY_MODE_DONTWAKE

	UFFDIO_WRITEPROTECT_MODE_WP = C.UFFDIO_WRITEPROTECT_MODE_WP

	UFFDIO_ZEROPAGE_MODE_DONTWAKE = C.UFFDIO_ZEROPAGE_MODE_DONTWAKE

	UFFDIO_API          = C.UFFDIO_API
	UFFDIO_REGISTER     = C.UFFDIO_REGISTER
	UFFDIO_UNREGISTER   = C.UFFDIO_UNREGISTER
	UFFDIO_COPY         = C.UFFDIO_COPY
	UFFDIO_ZEROPAGE     = C.UFFDIO_ZEROPAGE
	UFFDIO_WRITEPROTECT = C.UFFDIO_WRITEPROTECT
	UFFDIO_WAKE         = C.UFFDIO_WAKE
	UFFDIO_CONTINUE     = C.UFFDIO_CONTINUE

	UFFD_PAGEFAULT_FLAG_WRITE = C.UFFD_PAGEFAULT_FLAG_WRITE
	UFFD_PAGEFAULT_FLAG_MINOR = C.UFFD_PAGEFAULT_FLAG_MINOR
	UFFD_PAGEFAULT_FLAG_WP    = C.UFFD_PAGEFAULT_FLAG_WP

	UFFD_FEATURE_MISSING_HUGETLBFS = C.UFFD_FEATURE_MISSING_HUGETLBFS
	UFFD_FEATURE_MISSING_SHMEM     = C.UFFD_FEATURE_MISSING_SHMEM
	UFFD_FEATURE_EVENT_REMOVE      = C.UFFD_FEATURE_EVENT_REMOVE
	UFFD_FEATURE_WP_ASYNC          = C.UFFD_FEATURE_WP_ASYNC
)

type (
	CULong = C.ulonglong
	CUChar = C.uchar
	CLong  = C.longlong

	UffdMsg       = C.struct_uffd_msg
	UffdPagefault = C.struct_uffd_pagefault
	UffdRemove    = C.struct_uffd_remove

	UffdioAPI          = C.struct_uffdio_api
	UffdioRegister     = C.struct_uffdio_register
	UffdioRange        = C.struct_uffdio_range
	UffdioCopy         = C.struct_uffdio_copy
	UffdioZero         = C.struct_uffdio_zeropage
	UffdioWriteProtect = C.struct_uffdio_writeprotect
	UffdioContinue     = C.struct_uffdio_continue
)

func newUffdioAPI(api, features CULong) UffdioAPI {
	return UffdioAPI{
		api:      api,
		features: features,
	}
}

func newUffdioRange(start, length CULong) UffdioRange {
	return UffdioRange{
		start: start,
		len:   length,
	}
}

func newUffdioRegister(start, length, mode CULong) UffdioRegister {
	return UffdioRegister{
		_range: newUffdioRange(start, length),
		mode:   mode,
	}
}

func newUffdioCopy(b []byte, address CULong, pagesize CULong, mode CULong, bytesCopied CLong) UffdioCopy {
	return UffdioCopy{
		src:  CULong(uintptr(unsafe.Pointer(&b[0]))),
		dst:  address,
		len:  pagesize,
		mode: mode,
		copy: bytesCopied,
	}
}

func newUffdioZero(address, pagesize, mode CULong) UffdioZero {
	return UffdioZero{
		_range:   newUffdioRange(address, pagesize),
		mode:     mode,
		zeropage: 0,
	}
}

func newUffdioWriteProtect(address, pagesize, mode CULong) UffdioWriteProtect {
	return UffdioWriteProtect{
		_range: newUffdioRange(address, pagesize),
		mode:   mode,
	}
}

func getMsgEvent(msg *UffdMsg) CUChar {
	return msg.event
}

func getMsgArg(msg *UffdMsg) [24]byte {
	return msg.arg
}

func getPagefaultAddress(pagefault *UffdPagefault) uintptr {
	return uintptr(pagefault.address)
}

// Fd is a helper type that wraps uffd fd.
type Fd uintptr

// copy requires UFFDIO_COPY_MODE_WP when both MISSING and WP tracking are active.
func (f Fd) copy(addr, pagesize uintptr, data []byte, mode CULong) error {
	if len(data) == 0 {
		return errors.New("cannot copy from an empty buffer")
	}

	// UFFDIO_COPY hides src as an integer, so keep data pinned while the kernel reads it.
	var pinner runtime.Pinner
	pinner.Pin(&data[0])
	defer pinner.Unpin()

	cpy := newUffdioCopy(data, CULong(addr)&^CULong(pagesize-1), CULong(pagesize), mode, 0)

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f), UFFDIO_COPY, uintptr(unsafe.Pointer(&cpy))); errno != 0 {
		return errno
	}

	return classifyCopyResult(int64(cpy.copy), int64(pagesize))
}

// classifyCopyResult turns the UFFDIO_COPY cpy.copy field into a Go error.
// The kernel encodes a negated errno on failure (most commonly -EAGAIN when
// mmap_changing is set), and a short positive count when the copy was
// preempted mid-page (e.g. hugetlb). Both partial outcomes surface as EAGAIN;
// the caller defers the fault for retry on the next poll iteration (via the
// deferred queue + wakeup pipe), the kernel does not auto-redeliver.
func classifyCopyResult(bytesCopied, pagesize int64) error {
	if bytesCopied < 0 {
		return syscall.Errno(-bytesCopied)
	}

	if bytesCopied != pagesize {
		return syscall.EAGAIN
	}

	return nil
}

// cont maps a page already in the page cache of the shared guest memory; DONTWAKE has the same bit as for UFFDIO_COPY.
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

func (f Fd) zero(addr, pagesize uintptr, mode CULong) error {
	zero := newUffdioZero(CULong(addr)&^CULong(pagesize-1), CULong(pagesize), mode)

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f), UFFDIO_ZEROPAGE, uintptr(unsafe.Pointer(&zero))); errno != 0 {
		return errno
	}

	if zero.zeropage != CLong(pagesize) {
		return fmt.Errorf("UFFDIO_ZEROPAGE copied %d bytes, expected %d", zero.zeropage, pagesize)
	}

	return nil
}

// writeProtectRange write-protects (mode UFFDIO_WRITEPROTECT_MODE_WP) or
// unprotects (mode 0) the range [start, start+length), spanning any number of
// pages of size pagesize. start and length must be page-aligned (fault
// addresses need aligning down to their page base first); no masking is
// applied. Clearing protection also wakes any threads blocked on a WP fault
// in the range.
func (f Fd) writeProtectRange(start, length, pagesize uintptr, mode CULong) error {
	if start&(pagesize-1) != 0 {
		return fmt.Errorf("writeProtectRange: start %#x is not aligned to page size %#x", start, pagesize)
	}
	if length&(pagesize-1) != 0 {
		return fmt.Errorf("writeProtectRange: length %#x is not aligned to page size %#x", length, pagesize)
	}

	writeProtect := newUffdioWriteProtect(CULong(start), CULong(length), mode)

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f), UFFDIO_WRITEPROTECT, uintptr(unsafe.Pointer(&writeProtect))); errno != 0 {
		return errno
	}

	return nil
}

func (f Fd) wake(addr, pagesize uintptr) error {
	uffdRange := newUffdioRange(CULong(addr)&^CULong(pagesize-1), CULong(pagesize))

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f), UFFDIO_WAKE, uintptr(unsafe.Pointer(&uffdRange))); errno != 0 {
		return errno
	}

	return nil
}

// copyPage publishes one host page into the shared baseline through the
// orchestrator's own mapping of it, so the page lands in the memfd. EEXIST
// means another lease loaded it first.
func (f Fd) copyPage(addr uintptr, data []byte) error {
	if addr%uintptr(block.PAGE_SIZE) != 0 || len(data) != block.PAGE_SIZE {
		return fmt.Errorf("unaligned host-page COPY: addr %#x, %d bytes", addr, len(data))
	}

	var pinner runtime.Pinner
	pinner.Pin(&data[0])
	defer pinner.Unpin()

	cpy := newUffdioCopy(data, CULong(addr), CULong(len(data)), 0, 0)

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f), UFFDIO_COPY, uintptr(unsafe.Pointer(&cpy)))
	if errno == syscall.EEXIST {
		return nil
	}

	if errno != 0 {
		return errno
	}
	return classifyCopyResult(int64(cpy.copy), int64(block.PAGE_SIZE))
}

// zeropage installs a read-only zero page in a guest's private mapping of the
// baseline; guest writes CoW it. EEXIST: a competing fault already resolved
// the page, so only wake the pending fault.
func (f Fd) zeropage(addr, pagesize uintptr) error {
	if pagesize != uintptr(block.PAGE_SIZE) || addr%pagesize != 0 {
		return fmt.Errorf("unaligned host-page ZEROPAGE: addr %#x, page size %#x", addr, pagesize)
	}

	zero := newUffdioZero(CULong(addr), CULong(pagesize), 0)

	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f), UFFDIO_ZEROPAGE, uintptr(unsafe.Pointer(&zero))); errno != 0 {
		if errno == syscall.EEXIST {
			return f.wake(addr, pagesize)
		}

		return errno
	}

	if zero.zeropage != CLong(pagesize) {
		return fmt.Errorf("UFFDIO_ZEROPAGE filled %d bytes, expected %d", zero.zeropage, pagesize)
	}

	return nil
}

func (f Fd) close() error {
	return syscall.Close(int(f))
}
