//go:build cgo

package block

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

func TestPopulateCopyInCReportsUnreadableSource(t *testing.T) {
	src, dst := truncatedSource(t)

	saved := pageCopyInC
	pageCopyInC = true
	t.Cleanup(func() { pageCopyInC = saved })

	require.ErrorIs(t, PopulateCopy(dst, src), unix.EFAULT)
	require.NoError(t, PopulateCopy(dst[:os.Getpagesize()], src[:os.Getpagesize()]))
}

// A source that may fault is copied in Go even with the C copy on: in C the
// fault would end the test binary.
func TestPopulateCopyInCReturnsAFaultAfterTheCheck(t *testing.T) {
	saved := pageCopyInC
	pageCopyInC = true
	t.Cleanup(func() { pageCopyInC = saved })
	src := faultsAfterCheck(t)
	dst := anonPages(t, len(src))

	err := PopulateCopy(dst, src)
	require.ErrorIs(t, err, unix.EFAULT)
	var fault *MemoryFaultError
	require.ErrorAs(t, err, &fault)
}

func TestPopulateCopyInCFillsPages(t *testing.T) {
	requirePopulate(t)
	saved := pageCopyInC
	pageCopyInC = true
	t.Cleanup(func() { pageCopyInC = saved })
	size := 2 * os.Getpagesize()

	// A cache file mapping, copied in Go.
	src := fileSource(t, size)
	dst := anonPages(t, size)
	require.NoError(t, PopulateCopy(dst, src))
	require.Equal(t, src, dst)

	// The zero page, copied in C.
	require.True(t, sourceCannotFault(header.EmptyHugePage[:size]))
	require.NoError(t, PopulateCopy(dst, header.EmptyHugePage[:size]))
	require.Equal(t, make([]byte, size), dst)
}

func TestPageFillInCFromARetiredMirrorFails(t *testing.T) {
	requirePopulate(t)
	saved := pageCopyInC
	pageCopyInC = true
	t.Cleanup(func() { pageCopyInC = saved })
	view, dst := retiredView(t)

	require.ErrorIs(t, PopulateCopy(dst, view), unix.EFAULT)
}
