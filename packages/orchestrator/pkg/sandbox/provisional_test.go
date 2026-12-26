//go:build linux

package sandbox

import (
	"context"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// fakeDiffSource is a block.DiffSource that is not a *block.DedupedMemfdCache,
// so buildProvisionalMemfile must decline to produce a provisional header.
type fakeDiffSource struct{}

func (fakeDiffSource) Close() error                            { return nil }
func (fakeDiffSource) ReadAt([]byte, int64) (int, error)       { return 0, nil }
func (fakeDiffSource) Slice(int64, int64) ([]byte, error)      { return nil, nil }
func (fakeDiffSource) Size() (int64, error)                    { return 0, nil }
func (fakeDiffSource) FileSize(context.Context) (int64, error) { return 0, nil }
func (fakeDiffSource) BlockSize() int64                        { return 0 }
func (fakeDiffSource) Path(context.Context) (string, error)    { return "", nil }

// buildProvisionalMemfile must fall back (return nil, nil, nil) when it can't
// apply, so the caller keeps using the deduped header: a non-memfd-dedup source,
// and a disabled flag.
func TestBuildProvisionalMemfile_FallsBack(t *testing.T) {
	t.Parallel()

	// Source is not a *block.DedupedMemfdCache → no provisional serving.
	h, d, swapDone := buildProvisionalMemfile(t.Context(), fakeDiffSource{}, true, nil, nil, nil)
	require.Nil(t, h)
	require.Nil(t, d)
	require.Nil(t, swapDone)

	// Disabled flag → no provisional serving.
	h, d, swapDone = buildProvisionalMemfile(t.Context(), fakeDiffSource{}, false, nil, nil, nil)
	require.Nil(t, h)
	require.Nil(t, d)
	require.Nil(t, swapDone)
}

// lateMetaProcess is a VMM whose export returns before it knows which blocks it keeps.
type lateMetaProcess struct {
	vmm.Process

	metaOut *utils.SetOnce[*header.DiffMetadata]
}

func (p *lateMetaProcess) ExportMemory(
	_ context.Context, _ *roaring.Bitmap, _ string, _ int64, _ *block.Memfd, _ bool, _ block.ReadonlyDevice, _, _ bool,
	_ block.DedupBudget, _ *roaring.Bitmap, metaOut *utils.SetOnce[*header.DiffMetadata], _, _ bool, _ block.ReadonlyDevice,
) (block.DiffSource, error) {
	p.metaOut = metaOut

	return fakeDiffSource{}, nil
}

// The diff file holds only the blocks the export kept, so a header built from anything else reads the wrong ones.
func TestPauseProcessMemory_HeaderWaitsForTheExportedBlocks(t *testing.T) {
	t.Parallel()

	const blockSize = header.HugepageSize
	parent, child := uuid.New(), uuid.New()
	original, err := header.NewHeader(header.NewTemplateMetadata(parent, blockSize, 4*blockSize), nil)
	require.NoError(t, err)
	dirty := &header.DiffMetadata{Dirty: roaring.BitmapOf(0, 1, 2), Empty: roaring.New(), BlockSize: blockSize}

	p := &lateMetaProcess{}
	_, h, _, _, _, _, err := pauseProcessMemory(t.Context(), child, original, dirty, t.TempDir(), p,
		nil, true, nil, false, false, block.DedupBudget{}, false, false, nil)
	require.NoError(t, err)
	_, err = h.Result()
	require.ErrorIs(t, err, utils.NotSetError{}, "the export has not said yet what it kept")

	require.NoError(t, p.metaOut.SetValue(&header.DiffMetadata{Dirty: roaring.BitmapOf(1), Empty: roaring.New(), BlockSize: blockSize}), "only the export resolves it")
	got, err := h.WaitWithContext(t.Context())
	require.NoError(t, err)
	for block, want := range []uuid.UUID{parent, child, parent, parent} {
		m, err := got.GetShiftedMapping(t.Context(), int64(block)*blockSize)
		require.NoError(t, err)
		require.Equal(t, want, m.BuildId, "block %d", block)
	}
}
