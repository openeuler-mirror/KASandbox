//go:build linux

package prefetch

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

func TestCopyUnitBlocks(t *testing.T) {
	t.Parallel()

	host := int64(block.PAGE_SIZE)

	require.Equal(t, 1, copyUnitBlocks(host), "block == host page")
	require.Equal(t, 1, copyUnitBlocks(header.HugepageSize), "block larger than host page")
	require.Equal(t, 16, copyUnitBlocks(host/16), "16 blocks per host page")
	require.Equal(t, 1, copyUnitBlocks(0), "unknown block size")
}

func TestExpandToUnits(t *testing.T) {
	t.Parallel()

	// unitBlocks <= 1 keeps the recorded indices as they are.
	in := []uint64{3, 4, 9}
	require.Equal(t, in, expandToUnits(in, 1))

	// Every unit touched by a recorded index is listed in full, once, in order.
	got := expandToUnits([]uint64{3, 5, 20, 47, 48}, 16)
	want := make([]uint64, 0, 64)
	for i := range uint64(64) {
		want = append(want, i)
	}
	require.Equal(t, want, got)

	// The template mapping is in first-access order, not offset order: every
	// touched unit is still listed exactly once, at its first access.
	got = expandToUnits([]uint64{20, 3, 40, 21, 5, 1}, 16)
	want = want[:0]
	for _, start := range []uint64{16, 0, 32} {
		for i := range uint64(16) {
			want = append(want, start+i)
		}
	}
	require.Equal(t, want, got)

	// Units without recorded indices are left out.
	got = expandToUnits([]uint64{1, 40}, 16)
	want = want[:0]
	for i := range uint64(16) {
		want = append(want, i)
	}
	for i := range uint64(16) {
		want = append(want, 32+i)
	}
	require.Equal(t, want, got)
}

func TestPlanExtentsKeepsWholeUnits(t *testing.T) {
	t.Parallel()

	// Unit size 1 is the original coalescing.
	indices := []uint64{1, 2, 3, 7}
	_, extents := planExtents(indices, 2, 1)
	require.Equal(t, coalesceIndices(indices, 2), extents)

	// 16-block units, cap of 20 blocks: the cap rounds up to 32, and every
	// extent starts and ends on a unit boundary.
	expanded, extents := planExtents([]uint64{0, 17, 33, 50, 100}, 20, 16)
	require.Len(t, expanded, 5*16)
	require.Equal(t, []extent{
		{startIdx: 0, blocks: 32},
		{startIdx: 32, blocks: 32},
		{startIdx: 96, blocks: 16},
	}, extents)
	for _, e := range extents {
		require.Zero(t, e.startIdx%16)
		require.Zero(t, e.blocks%16)
	}

	// Access-ordered input: extents follow the first access of each unit.
	_, extents = planExtents([]uint64{40, 3, 20}, 64, 16)
	require.Equal(t, []extent{
		{startIdx: 32, blocks: 16},
		{startIdx: 0, blocks: 32},
	}, extents)

	// Coalescing off (cap 1) still yields one unit per extent.
	_, extents = planExtents([]uint64{5, 6, 40}, 1, 16)
	require.Equal(t, []extent{
		{startIdx: 0, blocks: 16},
		{startIdx: 32, blocks: 16},
	}, extents)
}

// TestFetchWorkerSplitsExtentIntoHostPageCopies checks the copy phase with
// 4 KiB blocks under a 64 KiB host page: a fetched extent is handed to
// Prefault one whole host page at a time, each carrying its own bytes.
func TestFetchWorkerSplitsExtentIntoHostPageCopies(t *testing.T) {
	t.Parallel()

	const blockSize = 4096
	const unitBlocks = 16
	const unitSize = blockSize * unitBlocks

	log, err := logger.NewDevelopmentLogger()
	require.NoError(t, err)

	p := &Prefetcher{logger: log, source: &fakeSlicer{blockSize: blockSize}}

	fetchCh := make(chan extent, 1)
	fetchCh <- extent{startIdx: 16, blocks: 2 * unitBlocks}
	close(fetchCh)

	copyCh := make(chan prefetchData, 2)

	var fetched, skipped atomic.Uint64
	p.fetchWorker(t.Context(), fetchCh, copyCh, blockSize, unitBlocks, nil, &fetched, &skipped)
	close(copyCh)

	require.EqualValues(t, 2*unitBlocks, fetched.Load(), "fetched counts blocks")
	require.Zero(t, skipped.Load())

	var got []prefetchData
	for d := range copyCh {
		got = append(got, d)
	}
	require.Len(t, got, 2)

	for i, d := range got {
		wantOff := int64(16*blockSize + i*unitSize)
		require.Equal(t, wantOff, d.offset)
		require.Len(t, d.data, unitSize)
		for j, b := range d.data {
			if b != byte(wantOff+int64(j)) {
				t.Fatalf("copy %d byte %d = %d, want %d", i, j, b, byte(wantOff+int64(j)))
			}
		}
	}
}
