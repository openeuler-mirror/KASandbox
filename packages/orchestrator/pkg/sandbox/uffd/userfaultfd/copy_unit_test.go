//go:build linux

package userfaultfd

import (
	"os"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

func TestUffdCopySize(t *testing.T) {
	t.Parallel()

	host := uintptr(block.PAGE_SIZE)

	// 4 KiB regions are installed in whole host pages (64 KiB on a 64 KiB
	// host, unchanged on a 4 KiB host).
	assert.Equal(t, max(uintptr(header.PageSize), host), uffdCopySize(header.PageSize))
	// Hugepage regions are already a multiple of the host page.
	assert.Equal(t, uintptr(header.HugepageSize), uffdCopySize(header.HugepageSize))
}

func TestArmWriteProtectRefusedWhenHostPageIsLarger(t *testing.T) {
	t.Parallel()

	u := NewStateOnly(block.NewTracker(), header.PageSize, logger.NewNopLogger())
	u.copySize = 16 * header.PageSize

	err := u.ArmWriteProtect(roaring.BitmapOf(0))
	require.ErrorIs(t, err, errWPLargerHostPage)
}

// TestServeInstallsWholeCopyUnit emulates a 64 KiB host page over 4 KiB
// memfile blocks: every fault must install, and record, the whole host page.
// The kernel on a 4 KiB test host accepts the 64 KiB-aligned 64 KiB copies the
// handler issues, so the 64 KiB-host code path runs unchanged.
//
//nolint:tparallel // matrix arms intentionally serial; see runMatrix doc.
func TestServeInstallsWholeCopyUnit(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("skipping test as not running as root")
	}

	const copySize = 64 * 1024
	const unitBlocks = copySize / header.PageSize

	// unitOffsets returns the byte offsets of the blocks of a copy unit.
	unitOffsets := func(unit int) []uint {
		out := make([]uint, 0, unitBlocks)
		for b := range unitBlocks {
			out = append(out, uint((unit*unitBlocks+b)*header.PageSize))
		}

		return out
	}

	tt := testConfig{
		name:          "4k blocks, 64k copy unit",
		pagesize:      header.PageSize,
		numberOfPages: 4 * unitBlocks,
		copySize:      copySize,
		// No write-protect: the target (Firecracker 1.8 on 4.19, 64 KiB
		// pages) has none, and arm64 6.6 test hosts reject uffd-wp.
		missingOnly: true,
	}

	runMatrix(t, tt, func(t *testing.T, cfg testConfig) {
		t.Helper()

		ctx := t.Context()

		h, err := configureCrossProcessTest(ctx, t, cfg)
		require.NoError(t, err)

		faultReadBlock := func(offset int64) []byte {
			t.Helper()
			got, err := faultRead((*h.memoryArea)[offset : offset+header.PageSize])
			require.NoError(t, err)

			return got
		}

		// 1. A read in the middle of unit 0 installs all of unit 0 as Clean.
		wantBlock5, err := h.data.Slice(ctx, 5*header.PageSize, header.PageSize)
		require.NoError(t, err)
		assert.Equal(t, wantBlock5, faultReadBlock(5*header.PageSize))

		states, err := h.awaitPageState(ctx, uint((unitBlocks-1)*header.PageSize), block.Clean)
		require.NoError(t, err)
		assert.Equal(t, unitOffsets(0), states.clean)
		assert.Empty(t, states.faulted)
		assert.Empty(t, states.zero)
		assert.Empty(t, states.removed)

		// Every block of unit 0 now reads back the source without another
		// fault: one fault, at the unit start (the aligned address).
		for b := range unitBlocks {
			off := int64(b * header.PageSize)
			want, sErr := h.data.Slice(ctx, off, header.PageSize)
			require.NoError(t, sErr)
			assert.Equal(t, want, faultReadBlock(off), "unit 0 block %d content", b)
		}

		faults, err := h.client.FaultOffsets()
		require.NoError(t, err)
		assert.Equal(t, []int64{0}, faults)

		// 2. A write into unit 1 installs all of unit 1 as Dirty.
		writeOff := int64((unitBlocks + 3) * header.PageSize)
		writePayload, err := h.data.Slice(ctx, writeOff, header.PageSize)
		require.NoError(t, err)
		require.NoError(t, faultWrite((*h.memoryArea)[writeOff:writeOff+header.PageSize], writePayload))

		states, err = h.awaitPageState(ctx, uint((2*unitBlocks-1)*header.PageSize), block.Dirty)
		require.NoError(t, err)
		assert.Equal(t, unitOffsets(1), states.faulted)
		assert.Equal(t, unitOffsets(0), states.clean)

		for b := range unitBlocks {
			off := int64((unitBlocks + b) * header.PageSize)
			want, sErr := h.data.Slice(ctx, off, header.PageSize)
			require.NoError(t, sErr)
			assert.Equal(t, want, faultReadBlock(off), "unit 1 block %d content", b)
		}

		faults, err = h.client.FaultOffsets()
		require.NoError(t, err)
		assert.Equal(t, []int64{0, copySize}, faults)

		if !cfg.removeEnabled {
			return
		}

		// 3. MADV_DONTNEED of unit 0 (aligned to copySize) records all of it
		// Removed; the next read at a non-64K-aligned offset zero-fills the
		// whole unit and records it Zero.
		require.NoError(t, h.executeOperation(ctx, operation{offset: 0, mode: operationModeRemove, pages: unitBlocks}))

		states, err = h.awaitPageState(ctx, uint((unitBlocks-1)*header.PageSize), block.Removed)
		require.NoError(t, err)
		assert.Equal(t, unitOffsets(0), states.removed)

		zeros := make([]byte, header.PageSize)
		assert.Equal(t, zeros, faultReadBlock(3*header.PageSize), "removed block must read back as zeros")
		for b := range unitBlocks {
			assert.Equal(t, zeros, faultReadBlock(int64(b*header.PageSize)), "removed unit 0 block %d must be zero", b)
		}

		states, err = h.awaitPageState(ctx, uint((unitBlocks-1)*header.PageSize), block.Zero)
		require.NoError(t, err)
		assert.Equal(t, unitOffsets(0), states.zero)
		assert.Empty(t, states.removed)
	})
}
