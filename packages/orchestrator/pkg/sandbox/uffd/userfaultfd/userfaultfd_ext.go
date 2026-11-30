//go:build linux

package userfaultfd

import (
	"context"
	"errors"
	"sync"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"golang.org/x/sys/unix"
)

// pageSlicer is implemented by sources that can hand out a resident view of a
// page (the mmap'd template cache, or bytes the prefetcher already fetched),
// letting faultPage install it without copying it into a scratch buffer first.
type pageSlicer interface {
	Slice(ctx context.Context, off, length int64) ([]byte, error)
}

// UseSharedMemory makes the handler write the pages into the guest memory
// memfd fd and map them with UFFDIO_CONTINUE instead of copying them with
// UFFDIO_COPY. The memory must be registered for minor faults. It takes
// ownership of fd and must be called before Serve.
func (u *Userfaultfd) UseSharedMemory(fd int) error {
	var size int64
	for _, r := range u.ma.Regions {
		size = max(size, int64(r.Offset+r.Size))
	}

	shared, err := newSharedMemory(fd, size, int64(u.pageSize))
	if err != nil {
		return err
	}
	u.shared = shared

	return nil
}

// install puts size bytes of data, or a zero page for nil data, at addr. With the shared
// guest memory the page is written once into the memfd and mapped with
// UFFDIO_CONTINUE, which reports EEXIST for a mapped page like UFFDIO_COPY.
func (u *Userfaultfd) install(addr uintptr, offset int64, data []byte, size uintptr, mode CULong) error {
	if u.shared == nil || mode&UFFDIO_COPY_MODE_WP != 0 {
		if data == nil {
			data = header.EmptyHugePage[:size]
		}

		return u.fd.copy(addr, size, data, mode)
	}

	if err := u.shared.write(offset, data); err != nil {
		return err
	}

	return u.fd.cont(addr, size, mode)
}

// forgetShared drops removed pages from the shared guest memory bookkeeping.
func (u *Userfaultfd) forgetShared(startIdx, endIdx uint32) {
	if u.shared != nil {
		u.shared.forget(startIdx, endIdx)
	}
}

// mapWrittenPage maps a page that a minor fault reports: it is in the memfd
// but not mapped for this access. EEXIST means it was mapped meanwhile; wake
// then, as a failed UFFDIO_CONTINUE does not.
func (u *Userfaultfd) mapWrittenPage(minor bool, addr uintptr) {
	if !minor {
		return
	}
	if err := u.fd.cont(addr, u.pageSize, 0); err != nil {
		u.fd.wake(addr, u.pageSize) //nolint:errcheck // best-effort; a retried fault is served again
	}
}

var unexpectedMinorWarned sync.Once

// mapUnexpectedMinor maps the page of a minor fault that comes while the
// handler copies pages (no shared guest memory), instead of closing the uffd
// and with it the sandbox. The Firecracker of this tree registers memfd guest
// memory for minor faults whenever the kernel can (fc-versions patch 0002), also
// for the resumes that copy, so a fault on a page that is in the memfd but not
// mapped comes as minor here too: in the window of a hole punch (MADV_REMOVE)
// after the page is unmapped and before it leaves the memfd, for one. In this
// mode only the handler's own UFFDIO_COPY and the guest put pages into the
// memfd, so the page there is the guest's current one.
func (u *Userfaultfd) mapUnexpectedMinor(ctx context.Context, addr uintptr) {
	unexpectedMinorWarned.Do(func() {
		u.logger.Warn(ctx, "uffd: minor fault without shared guest memory, mapping the page that is in the memfd")
	})
	u.mapWrittenPage(true, addr)
}

// installFromView is the zero-copy fast path of faultPage: install straight
// from the source's view. Any failure to get a full view, or EFAULT because the
// view's mapping went away, reports not done, and faultPage goes on with the
// ReadAt path and its retries. The view covers copySize, the unit UFFDIO_COPY
// takes on this host, as the ReadAt path does.
func (u *Userfaultfd) installFromView(ctx context.Context, source any, addr uintptr, offset int64, copySize uintptr, mode CULong) (bool, error) {
	slicer, ok := source.(pageSlicer)
	if !ok {
		return false, nil
	}
	view, err := slicer.Slice(ctx, offset, int64(copySize))
	if err != nil || len(view) != int(copySize) {
		return false, nil
	}
	writeErr := u.install(addr, offset, view, copySize, mode)

	return !errors.Is(writeErr, unix.EFAULT), writeErr
}
