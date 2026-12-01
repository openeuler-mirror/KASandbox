//go:build linux

package userfaultfd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

func TestDirectDataSourceReadAtRecoversAFault(t *testing.T) {
	pageSize := os.Getpagesize()
	f, err := os.CreateTemp(t.TempDir(), "source")
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	require.NoError(t, f.Truncate(int64(2*pageSize)))

	view, err := unix.Mmap(int(f.Fd()), 0, 2*pageSize, unix.PROT_READ, unix.MAP_SHARED)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(view) })
	// Reading the second page of the view now raises SIGBUS.
	require.NoError(t, f.Truncate(int64(pageSize)))

	buf := make([]byte, 2*pageSize)
	_, err = directDataSource{data: view}.ReadAt(t.Context(), buf, 0)
	var fault *block.MemoryFaultError
	require.ErrorAs(t, err, &fault)

	n, err := directDataSource{data: view[:pageSize]}.ReadAt(t.Context(), buf, 0)
	require.NoError(t, err)
	require.Equal(t, pageSize, n)
}
