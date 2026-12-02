package block

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

func anonPages(t *testing.T, size int) []byte {
	t.Helper()
	m, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(m) })

	return m
}

// requirePopulate skips on kernels before 5.14 (such as openEuler 22.03's 5.10), which lack MADV_POPULATE_READ/WRITE.
func requirePopulate(t *testing.T) {
	t.Helper()
	m := anonPages(t, os.Getpagesize())
	for _, advice := range []int{unix.MADV_POPULATE_READ, unix.MADV_POPULATE_WRITE} {
		if err := unix.Madvise(m, advice); err != nil {
			t.Skipf("MADV_POPULATE_READ/WRITE unavailable: %v", err)
		}
	}
}

// truncatedSource maps two pages of a file and shrinks it to one, so reading the second page raises SIGBUS.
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

	return src, anonPages(t, size)
}

func TestPopulateCopyReportsUnreadableSource(t *testing.T) {
	src, dst := truncatedSource(t)
	require.ErrorIs(t, PopulateCopy(dst, src), unix.EFAULT)
	require.NoError(t, PopulateCopy(dst[:os.Getpagesize()], src[:os.Getpagesize()]))
}

func TestFaultInTheCopyIsEFAULT(t *testing.T) {
	src, dst := truncatedSource(t)
	// The check would refuse the truncated page, so the copy runs without it.
	faults := []error{copyFaultSafe(dst, src)}
	// A resident page made inaccessible passes the check and faults in the copy, as a reclaimed cache page may.
	gone := anonPages(t, os.Getpagesize())
	gone[0] = 1
	require.NoError(t, unix.Mprotect(gone, unix.PROT_NONE))
	require.NoError(t, populateSourceForRead(gone), "the check must pass, or the copy is not reached")
	faults = append(faults, PopulateCopy(anonPages(t, len(gone)), gone))
	for _, err := range faults {
		require.ErrorIs(t, err, unix.EFAULT)
		var fault *MemoryFaultError
		require.ErrorAs(t, err, &fault)
	}
}

func TestPopulateCopyFillsPages(t *testing.T) {
	requirePopulate(t)
	size := 2 * os.Getpagesize()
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
	dst := anonPages(t, size)
	require.NoError(t, PopulateCopy(dst, src))
	require.Equal(t, content, dst)
	require.NoError(t, PopulateCopy(dst, nil))
	require.Equal(t, content, dst)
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
