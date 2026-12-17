//go:build linux

package userfaultfd

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

// sharedBaseResource is the per-build baseline: a sealed memfd the VMs map as
// guest RAM, plus the orchestrator's own mapping of it registered for MISSING
// faults, so a COPY into that mapping publishes the page into the memfd.
type sharedBaseResource struct {
	memfd   int
	mapping []byte
	uffd    Fd
}

func newSharedBaseResource(size, pageSize int64) (_ baseResource, retErr error) {
	if pageSize != int64(block.PAGE_SIZE) || int64(int(size)) != size {
		return nil, errors.New("unsupported shared baseline geometry")
	}
	fd, err := unix.MemfdCreate("e2b-shared-baseline", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, fmt.Errorf("create baseline memfd: %w", err)
	}
	r := &sharedBaseResource{memfd: fd, uffd: Fd(^uintptr(0))}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, r.close())
		}
	}()
	if err := unix.Ftruncate(fd, size); err != nil {
		return nil, fmt.Errorf("size baseline memfd: %w", err)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_SEAL); err != nil {
		return nil, fmt.Errorf("seal baseline layout: %w", err)
	}
	r.mapping, err = unix.Mmap(fd, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_NORESERVE)
	if err != nil {
		return nil, fmt.Errorf("map baseline memfd: %w", err)
	}
	if err := unix.Madvise(r.mapping, unix.MADV_NOHUGEPAGE); err != nil {
		return nil, fmt.Errorf("disable baseline THP: %w", err)
	}
	// USER_MODE_ONLY permits operation on systems that restrict kernel faults.
	const uffdUserModeOnly = 1
	uffd, _, errno := syscall.Syscall(NR_userfaultfd, uintptr(unix.O_CLOEXEC|unix.O_NONBLOCK|uffdUserModeOnly), 0, 0)
	if errno != 0 {
		return nil, fmt.Errorf("baseline userfaultfd: %w", errno)
	}
	r.uffd = Fd(uffd)
	api := newUffdioAPI(UFFD_API, UFFD_FEATURE_MISSING_SHMEM)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uffd, UFFDIO_API, uintptr(unsafe.Pointer(&api))); errno != 0 {
		return nil, fmt.Errorf("baseline UFFDIO_API: %w", errno)
	}
	reg := newUffdioRegister(CULong(uintptr(unsafe.Pointer(&r.mapping[0]))), CULong(size), UFFDIO_REGISTER_MODE_MISSING)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uffd, UFFDIO_REGISTER, uintptr(unsafe.Pointer(&reg))); errno != 0 {
		return nil, fmt.Errorf("baseline UFFDIO_REGISTER: %w", errno)
	}

	return r, nil
}

func (r *sharedBaseResource) fd() int { return r.memfd }

func (r *sharedBaseResource) copyPage(offset int64, data []byte) error {
	err := r.uffd.copyPage(uintptr(unsafe.Pointer(&r.mapping[offset])), data)
	runtime.KeepAlive(r.mapping)
	return err
}

func (r *sharedBaseResource) close() error {
	var err error
	if r.mapping != nil {
		err = errors.Join(err, unix.Munmap(r.mapping))
		r.mapping = nil
	}
	if r.uffd != Fd(^uintptr(0)) {
		err = errors.Join(err, r.uffd.close())
		r.uffd = Fd(^uintptr(0))
	}
	if r.memfd >= 0 {
		err = errors.Join(err, unix.Close(r.memfd))
		r.memfd = -1
	}
	return err
}
