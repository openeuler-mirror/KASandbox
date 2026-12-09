//go:build linux

package userfaultfd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/memory"
)

func TestPrefaultReportsABusySandbox(t *testing.T) {
	t.Parallel()
	u := &Userfaultfd{}
	u.settleRequests.Lock()
	_, err := u.Prefault(t.Context(), 0, nil)
	require.ErrorIs(t, err, ErrPrefaultBusy)
	u.settleRequests.Unlock()
	u.closed = true
	_, err = u.Prefault(t.Context(), 0, nil)
	require.ErrorIs(t, err, ErrClosed)
	require.True(t, u.settleRequests.TryLock(), "the read lock is given back")
}

type hostPageSnapshotReader struct {
	PageReader
	blockSize int64
}

func (r hostPageSnapshotReader) BlockSize() int64 { return r.blockSize }

func TestHostPageSizeMapping(t *testing.T) {
	t.Parallel()

	const pageSize = 64 << 10
	var snapshot PageReader = hostPageSnapshotReader{blockSize: pageSize}
	region := memory.Region{BaseHostVirtAddr: pageSize, Size: 2 * pageSize, Offset: 0, PageSize: pageSize}
	mapping := memory.NewMapping([]memory.Region{region})

	got, err := mappingPageSize(snapshot, mapping, pageSize)
	require.NoError(t, err)
	require.EqualValues(t, pageSize, got)

	_, err = mappingPageSize(snapshot, mapping, 4096)
	require.ErrorContains(t, err, "unsupported page size")

	_, err = mappingPageSize(hostPageSnapshotReader{blockSize: 4096}, mapping, pageSize)
	require.ErrorContains(t, err, "matching snapshot blocks")

	region.Offset = 4096
	_, err = mappingPageSize(snapshot, memory.NewMapping([]memory.Region{region}), pageSize)
	require.ErrorContains(t, err, "not aligned")
}
