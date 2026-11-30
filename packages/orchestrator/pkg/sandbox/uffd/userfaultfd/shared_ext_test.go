//go:build linux

package userfaultfd

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/memory"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/testutils"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// requirePopulate skips a test of the page fill, which checks the source with
// MADV_POPULATE_READ and faults the page in with MADV_POPULATE_WRITE. Both came
// with Linux 5.14; older kernels, such as the 5.10 of openEuler 22.03, refuse
// them with EINVAL.
func requirePopulate(t *testing.T) {
	t.Helper()
	m, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	defer unix.Munmap(m)
	for _, advice := range []int{unix.MADV_POPULATE_READ, unix.MADV_POPULATE_WRITE} {
		if err := unix.Madvise(m, advice); err != nil {
			t.Skipf("MADV_POPULATE_READ/WRITE unavailable: %v", err)
		}
	}
}

func TestSharedMemoryWritesEachPageOnce(t *testing.T) {
	requirePopulate(t)
	const pagesize = 4096

	fd, err := unix.MemfdCreate("shared-test", 0)
	require.NoError(t, err)
	require.NoError(t, unix.Ftruncate(fd, 4*pagesize))

	s, err := newSharedMemory(fd, 4*pagesize, pagesize)
	require.NoError(t, err)
	defer s.close()

	first := make([]byte, pagesize)
	first[0] = 1
	require.NoError(t, s.write(pagesize, first))
	assert.Equal(t, byte(1), s.data[pagesize])

	second := make([]byte, pagesize)
	second[0] = 2
	require.NoError(t, s.write(pagesize, second))
	assert.Equal(t, byte(1), s.data[pagesize], "a written page is not overwritten")

	require.NoError(t, s.write(2*pagesize, nil))
	assert.Equal(t, byte(0), s.data[2*pagesize])

	s.forget(1, 2)
	require.NoError(t, s.write(pagesize, second))
	assert.Equal(t, byte(2), s.data[pagesize], "a page given back is written again")

	require.NoError(t, s.close())
	assert.ErrorIs(t, s.write(0, first), errSharedMemoryClosed)
}

// A source page that cannot be read fails the fill instead of ending the
// process, and the page can still be filled afterwards.
func TestSharedMemoryWriteReturnsAnUnreadableSource(t *testing.T) {
	requirePopulate(t)
	pagesize := os.Getpagesize()

	fd, err := unix.MemfdCreate("shared-test", 0)
	require.NoError(t, err)
	require.NoError(t, unix.Ftruncate(fd, int64(pagesize)))

	s, err := newSharedMemory(fd, int64(pagesize), int64(pagesize))
	require.NoError(t, err)
	defer s.close()

	// The second page of a file truncated after it was mapped raises SIGBUS
	// when read.
	f, err := os.CreateTemp(t.TempDir(), "source")
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Truncate(int64(2*pagesize)))
	view, err := unix.Mmap(int(f.Fd()), 0, 2*pagesize, unix.PROT_READ, unix.MAP_SHARED)
	require.NoError(t, err)
	defer unix.Munmap(view)
	require.NoError(t, f.Truncate(int64(pagesize)))
	require.ErrorIs(t, s.write(0, view[pagesize:]), unix.EFAULT)

	// mincore shows this page resident, so the check before the copy passes
	// and the copy itself faults, as on a page of the cache file reclaimed in
	// between.
	gone, err := unix.Mmap(-1, 0, pagesize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	defer unix.Munmap(gone)
	gone[0] = 1
	require.NoError(t, unix.Mprotect(gone, unix.PROT_NONE))
	err = s.write(0, gone)
	require.ErrorIs(t, err, unix.EFAULT)
	var fault *block.MemoryFaultError
	require.ErrorAs(t, err, &fault)

	page := make([]byte, pagesize)
	page[0] = 7
	require.NoError(t, s.write(0, page))
	assert.Equal(t, page, s.data[:pagesize])
}

// Firecracker backs huge page guest memory with a memfd and registers it for
// missing and minor faults; prefaulted pages are written once and mapped.
func TestSharedMemoryPrefaultMapsPagesOnce(t *testing.T) {
	const pages = 4
	pagesize := uint64(header.HugepageSize)
	size := pages * pagesize

	memfd, err := unix.MemfdCreate("guest", unix.MFD_HUGETLB|unix.MFD_HUGE_2MB)
	if err != nil {
		t.Skipf("hugetlb memfd is not available: %v", err)
	}
	t.Cleanup(func() { unix.Close(memfd) })
	require.NoError(t, unix.Ftruncate(memfd, int64(size)))

	guest, err := unix.Mmap(memfd, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_NORESERVE)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(guest) })
	addr := uintptr(unsafe.Pointer(&guest[0]))

	fd, err := newFd(syscall.O_CLOEXEC | syscall.O_NONBLOCK)
	if errors.Is(err, unix.EPERM) {
		t.Skipf("userfaultfd is refused (vm.unprivileged_userfaultfd=0 without CAP_SYS_PTRACE): %v", err)
	}
	require.NoError(t, err)
	require.NoError(t, configureApi(fd, pagesize, false, true))
	if err := register(fd, addr, size, UFFDIO_REGISTER_MODE_MISSING|UFFDIO_REGISTER_MODE_MINOR); err != nil {
		fd.close()
		t.Skipf("minor faults of hugetlbfs are not supported: %v", err)
	}

	data := RandomPages(pagesize, pages)
	m := memory.NewMapping([]memory.Region{{BaseHostVirtAddr: addr, Size: uintptr(size), PageSize: uintptr(pagesize)}})

	u, err := NewUserfaultfdFromFd(uintptr(fd), data, m, 0, logger.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(func() { u.Close() })

	dup, err := unix.Dup(memfd)
	require.NoError(t, err)
	require.NoError(t, u.UseSharedMemory(dup))

	ctx := context.Background()
	prefault := func(i int) {
		offset := int64(i) * int64(pagesize)
		page, err := data.Slice(ctx, offset, int64(pagesize))
		require.NoError(t, err)
		_, err = u.Prefault(ctx, offset, page)
		require.NoError(t, err)
	}

	pagemap, err := testutils.NewPagemapReader()
	require.NoError(t, err)
	defer pagemap.Close()

	for i := range pages {
		prefault(i)

		// Nothing serves the faults here, so check the page is mapped before reading it.
		entry, err := pagemap.ReadEntry(addr + uintptr(i)*uintptr(pagesize))
		require.NoError(t, err)
		require.True(t, entry.IsPresent(), "page %d is not mapped", i)
	}

	require.Equal(t, data.Content(), guest)

	// A page the guest changed is not written again.
	guest[pagesize] ^= 0xff
	changed := guest[pagesize]
	prefault(1)
	require.Equal(t, changed, guest[pagesize])
}
