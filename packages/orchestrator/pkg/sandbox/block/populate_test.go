package block

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// probePopulate reports whether madvise knows MADV_POPULATE_READ and
// MADV_POPULATE_WRITE, which came with Linux 5.14. Older kernels, such as the
// 5.10 of openEuler 22.03, refuse both with EINVAL.
func probePopulate() error {
	m, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		return err
	}
	defer unix.Munmap(m)
	if err := unix.Madvise(m, unix.MADV_POPULATE_READ); err != nil {
		return err
	}

	return unix.Madvise(m, unix.MADV_POPULATE_WRITE)
}

// requirePopulate skips a test that needs MADV_POPULATE_READ and
// MADV_POPULATE_WRITE; see probePopulate.
func requirePopulate(t *testing.T) {
	t.Helper()
	if err := probePopulate(); err != nil {
		t.Skipf("MADV_POPULATE_READ/WRITE unavailable: %v", err)
	}
}

// truncatedSource maps two pages of a file and then shrinks the file to one
// page, so reading the second page of the returned mapping raises SIGBUS.
func truncatedSource(t *testing.T) (src, dst []byte) {
	t.Helper()
	requirePopulate(t)

	size := 2 * os.Getpagesize()
	f, err := os.CreateTemp(t.TempDir(), "source")
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	require.NoError(t, f.Truncate(int64(size)))

	src, err = unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ, unix.MAP_SHARED)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(src) })
	require.NoError(t, f.Truncate(int64(os.Getpagesize())))

	dst, err = unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(dst) })

	return src, dst
}

// faultsAfterCheck returns a page that mincore shows resident, so the check
// before the copy passes, but that faults when the copy reads it, as a page of
// a cache file does when it is reclaimed after the check and fails to read
// back.
func faultsAfterCheck(t *testing.T) []byte {
	t.Helper()
	requirePopulate(t)

	src := anonPages(t, os.Getpagesize())
	src[0] = 1
	require.NoError(t, unix.Mprotect(src, unix.PROT_NONE))
	require.NoError(t, populateSourceForRead(src), "the check must pass, or the copy is not reached")

	return src
}

// fileSource maps a file holding size random bytes.
func fileSource(t *testing.T, size int) []byte {
	t.Helper()

	content := make([]byte, size)
	_, err := rand.Read(content)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(path, content, 0o600))
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()

	src, err := unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ, unix.MAP_SHARED)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(src) })
	require.Equal(t, content, src)

	return src
}

func anonPages(t *testing.T, size int) []byte {
	t.Helper()

	m, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(m) })

	return m
}

func TestPopulateCopyGoReportsUnreadableSource(t *testing.T) {
	src, dst := truncatedSource(t)

	require.ErrorIs(t, populateCopyGo(dst, src), unix.EFAULT)
	require.NoError(t, populateCopyGo(dst[:os.Getpagesize()], src[:os.Getpagesize()]))
}

// The check refuses the truncated page, so it is copied here without one: the
// SIGBUS in the copy itself must come back as an error.
func TestCopyFaultSafeReturnsSIGBUS(t *testing.T) {
	src, dst := truncatedSource(t)

	err := copyFaultSafe(dst, src)
	require.ErrorIs(t, err, unix.EFAULT)
	var fault *MemoryFaultError
	require.ErrorAs(t, err, &fault)
}

func TestPopulateCopyReturnsAFaultAfterTheCheck(t *testing.T) {
	src := faultsAfterCheck(t)
	dst := anonPages(t, len(src))

	err := PopulateCopy(dst, src)
	require.ErrorIs(t, err, unix.EFAULT)
	var fault *MemoryFaultError
	require.ErrorAs(t, err, &fault)
}

func TestPopulateCopyFillsPages(t *testing.T) {
	requirePopulate(t)
	size := 2 * os.Getpagesize()
	src := fileSource(t, size)
	dst := anonPages(t, size)

	require.NoError(t, PopulateCopy(dst, src))
	require.Equal(t, src, dst)

	// An empty source only faults the pages in.
	require.NoError(t, PopulateCopy(dst, nil))
	require.Equal(t, src, dst)
}

func TestResident(t *testing.T) {
	pageSize := os.Getpagesize()
	m, err := unix.Mmap(-1, 0, 2*pageSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(m) })

	// Only the first page has been touched.
	m[0] = 1
	addr := uintptr(unsafe.Pointer(&m[0]))
	require.True(t, resident(addr, uintptr(pageSize), uintptr(pageSize)))
	require.False(t, resident(addr, uintptr(2*pageSize), uintptr(pageSize)))
}

func TestSourceCannotFault(t *testing.T) {
	require.True(t, sourceCannotFault(header.EmptyHugePage[4096:8192]))
	require.False(t, sourceCannotFault(make([]byte, 4096)))

	buf := make([]byte, 1<<20)
	require.False(t, sourceCannotFault(buf[4096:8192]))

	saved := mirrorState.Swap(&deviceMirror{buildID: "b", size: int64(len(buf)), bufs: [][]byte{buf}})
	t.Cleanup(func() { mirrorState.Store(saved) })
	require.True(t, sourceCannotFault(buf[4096:8192]))
	require.False(t, sourceCannotFault(make([]byte, 4096)))
}
