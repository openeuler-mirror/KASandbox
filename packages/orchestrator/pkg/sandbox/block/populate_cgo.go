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

// pageCopyInC copies in C: a cgo call counts as a system call, so a long copy does not hold up a stop-the-world.
var pageCopyInC = os.Getenv("E2B_PAGE_COPY_CGO") == "1"

var pageCopyInCLogged sync.Once

// PopulateCopy faults dst in for writing and copies src, if any, into it; a memory fault in the copy is EFAULT.
func PopulateCopy(dst, src []byte) error {
	// Go recovers a memory fault only in Go code, so C copies only sources a read cannot fault on.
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
