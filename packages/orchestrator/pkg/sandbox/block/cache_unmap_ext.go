//go:build linux

package block

import (
	"context"
	"time"
	"unsafe"

	"github.com/edsrzf/mmap-go"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// viewGrace is how long the address range of a closed cache stays reserved.
// Slice hands out views of the mapping without holding the cache's lock, and
// the uffd handler installs pages straight from them (installFromView). Were
// the range unmapped by a Close in between, a new mapping could take the
// same addresses, and UFFDIO_COPY would read that instead, silently writing
// wrong data into the guest. A view is in use for microseconds. A variable
// for the tests.
var viewGrace = 30 * time.Second

// ViewMaxAge is how long after a Slice its view may still be read, with
// margin: the cache may be closed right after the Slice, and its addresses
// stay reserved for viewGrace from the close. A reader that keeps views longer,
// queued pages of a prefetch, must drop older ones.
func ViewMaxAge() time.Duration {
	return viewGrace / 2
}

// unmapAfterViews releases the mapping m of a closing cache, as m.Unmap does,
// but keeps its address range reserved for viewGrace: the file mapping is
// replaced at once by an inaccessible anonymous one, so its pages go with the
// file and a late access through an old view faults (EFAULT for UFFDIO_COPY)
// instead of reading another mapping; the reservation is unmapped later.
func unmapAfterViews(m *mmap.MMap) error {
	b := []byte(*m)
	*m = nil
	if len(b) == 0 {
		return nil
	}

	if viewGrace > 0 {
		_, err := unix.MmapPtr(-1, 0, unsafe.Pointer(&b[0]), uintptr(len(b)), unix.PROT_NONE,
			unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_FIXED|unix.MAP_NORESERVE)
		if err == nil {
			// unix.Munmap finds the mapping by its slice, as mmap-go's Unmap
			// does, and unmaps the reservation now in its place.
			time.AfterFunc(viewGrace, func() {
				if err := unix.Munmap(b); err != nil {
					logger.L().Warn(context.Background(), "unmap the reserved range of a closed cache", zap.Error(err))
				}
			})

			return nil
		}
		logger.L().Warn(context.Background(), "reserve the range of a closed cache, unmapping it now", zap.Error(err))
	}

	return unix.Munmap(b)
}
