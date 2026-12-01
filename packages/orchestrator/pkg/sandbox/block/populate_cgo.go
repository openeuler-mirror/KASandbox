//go:build cgo

package block

/*
#include <errno.h>
#include <string.h>
#include <sys/mman.h>

#ifndef MADV_POPULATE_WRITE
#define MADV_POPULATE_WRITE 23
#endif

static int populate_copy(void *dst, size_t ndst, const void *src, size_t nsrc) {
	while (madvise(dst, ndst, MADV_POPULATE_WRITE) != 0) {
		if (errno != EINTR)
			return errno;
	}
	if (nsrc > 0)
		memcpy(dst, src, nsrc);
	return 0;
}
*/
import "C"

import (
	"context"
	"os"
	"sync"
	"syscall"
	"unsafe"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// pageCopyInC moves the populate and the copy of PopulateCopy into C. A cgo
// call counts as a system call for the Go scheduler, so a goroutine copying
// huge pages gives its processor to other goroutines and does not delay a
// stop-the-world pause, the same as the kernel copy of UFFDIO_COPY or pwrite.
// A memory fault in C code ends the process, so only sources a read cannot
// fault on are copied in C; see PopulateCopy.
var pageCopyInC = os.Getenv("E2B_PAGE_COPY_CGO") == "1"

var pageCopyInCLogged sync.Once

// PopulateCopy faults in the pages of dst for writing and copies src into it,
// or only faults them in for an empty src. A memory fault in the copy is
// returned as EFAULT.
func PopulateCopy(dst, src []byte) error {
	// Go recovers a memory fault only in Go code. The C copy therefore takes
	// only the zero page and the current template mirror, which a read cannot
	// fault on. Any other source, such as a mapping of a cache file whose
	// resident page can be reclaimed and fail to read back before the copy
	// reaches it, is copied in Go by copyFaultSafe.
	n := min(len(dst), len(src))
	if !pageCopyInC || len(dst) == 0 || (n > 0 && !sourceCannotFault(src[:n])) {
		return populateCopyGo(dst, src)
	}

	pageCopyInCLogged.Do(func() {
		logger.L().Info(context.Background(), "page copy through cgo", zap.Int("bytes", len(dst)))
	})

	var s unsafe.Pointer
	if n > 0 {
		s = unsafe.Pointer(&src[0])
	}

	if rc := C.populate_copy(unsafe.Pointer(&dst[0]), C.size_t(len(dst)), s, C.size_t(n)); rc != 0 {
		return syscall.Errno(rc)
	}

	return nil
}
