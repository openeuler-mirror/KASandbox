//go:build linux

package uffd

import (
	"context"
	"fmt"
	"sync"
	"syscall"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/memory"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/userfaultfd"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"golang.org/x/sys/unix"
)

// SetSharedGuestMemory makes the handler serve huge pages through its own
// mapping of the guest memory memfd. Set once at resume, before Firecracker
// connects.
func (u *Uffd) SetSharedGuestMemory(v bool) {
	u.sharedGuestMemory.Store(v)
}

// WaitSettled waits, holding nothing, until no writer holds or wants the
// handler's settleRequests; see userfaultfd.ErrPrefaultBusy. It returns at
// once if the handler is not there.
func (u *Uffd) WaitSettled(ctx context.Context) {
	if handler, err := u.handler.WaitWithContext(ctx); err == nil {
		handler.WaitSettled()
	}
}

// minorFallbackWarned keeps the warning that Firecracker did not register the
// guest memory for minor faults to one per process: its cause (the kernel, the
// Firecracker build or the template's page size) repeats on every resume, so
// later resumes log it at debug level only.
var minorFallbackWarned sync.Once

// fdGuard holds the descriptors the kernel installed with a handshake message.
// The handshake takes the ones it uses; closeRest closes all others, so that a
// rejected or malformed message does not leak them: a leaked memfd keeps the
// sandbox's huge pages.
type fdGuard struct {
	fds   []int
	taken int
}

func newFdGuard(oob []byte) *fdGuard {
	g := &fdGuard{}
	msgs, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return g
	}
	for i := range msgs {
		if rights, err := syscall.ParseUnixRights(&msgs[i]); err == nil {
			g.fds = append(g.fds, rights...)
		}
	}

	return g
}

// take keeps the UFFD and the memfd, the first two descriptors of fds, which
// the handshake uses; closeRest closes the others.
func (g *fdGuard) take(fds []int) []int {
	fds = fds[:min(len(fds), 2)]
	g.taken = len(fds)

	return fds
}

func (g *fdGuard) closeRest() {
	for _, fd := range g.fds[min(g.taken, len(g.fds)):] {
		_ = syscall.Close(fd)
	}
}

// shareGuestMemory lets the handler write huge pages into the guest memory
// memfd and map them with UFFDIO_CONTINUE (uffd-minor, SetSharedGuestMemory).
// The handler maps its own writable view of the memfd, with its own fd, so the
// pause can take the memfd while pages are still written. Only memory
// registered for minor faults may be written this way: with missing faults
// alone, a vCPU touching a page that is in the memfd but not fully written yet
// would map it without asking the handler.
func (u *Uffd) shareGuestMemory(ctx context.Context, uffd *userfaultfd.Userfaultfd, regions []memory.Region, memfdFd int) error {
	minor := len(regions) > 0
	for _, r := range regions {
		minor = minor && r.UffdMinor
	}
	if u.sharedGuestMemory.Load() && !minor {
		minorFallbackWarned.Do(func() {
			u.logger.Warn(ctx, "uffd-minor: Firecracker did not register the guest memory for minor faults, using UFFDIO_COPY")
		})
		u.logger.Debug(ctx, "uffd-minor: guest memory not registered for minor faults, using UFFDIO_COPY")
		fallback.Note(ctx, "uffd.minor", "not_registered")
	}
	if u.sharedGuestMemory.Load() && minor && uffd.PageSize() == header.HugepageSize {
		// Close-on-exec from the start: a plain dup would leave a window
		// in which a concurrent fork hands this guest memory to another
		// Firecracker process.
		dup, err := unix.FcntlInt(uintptr(memfdFd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			// Not wrapped below, so the deferred cleanup would not close it.
			_ = unix.Close(memfdFd)

			return fmt.Errorf("failed to duplicate memfd: %w", err)
		}
		if err := uffd.UseSharedMemory(dup); err != nil {
			_ = unix.Close(dup)
			_ = unix.Close(memfdFd)

			return fmt.Errorf("failed to share guest memory: %w", err)
		}
	}

	return nil
}
