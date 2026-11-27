//go:build linux

package block

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// A run longer than one copy segment is split across the workers; the
// segments land in order in the cache.
func TestNewCacheFromMemfd_SegmentedRuns(t *testing.T) {
	t.Parallel()

	blockSize := int64(header.HugepageSize)
	memfd, expected := newTestMemfd(t, blockSize*24)

	// Blocks 1..19 form a run of 38 MiB (three segments), block 22 a separate one.
	dirty := roaring.New()
	dirty.AddRange(1, 20)
	dirty.Add(22)

	cache, err := NewCacheFromMemfd(t.Context(), blockSize, t.TempDir()+"/cache", memfd, dirty)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	got := make([]byte, blockSize*19)
	_, err = cache.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, expected[blockSize:blockSize*20], got)

	last := make([]byte, blockSize)
	_, err = cache.ReadAt(last, blockSize*19)
	require.NoError(t, err)
	require.Equal(t, expected[blockSize*22:blockSize*23], last)
}

// The comparison runs on the copy goroutine: metaOut carries only the changed
// blocks, and the cache packs them in order.
func TestNewCacheFromMemfdAsyncSkipUnchanged(t *testing.T) {
	t.Parallel()

	pageSize := int64(header.PageSize)
	memfd, data := newTestMemfd(t, pageSize*6)

	// Blocks 1 and 3 still match the parent, blocks 0, 2 and 4 changed.
	parent := append([]byte(nil), data...)
	for _, b := range []int64{0, 2, 4} {
		parent[b*pageSize] ^= 0xff
	}

	ctx, cancel := context.WithCancel(t.Context())
	metaOut := utils.NewSetOnce[*header.DiffMetadata]()
	input := &header.DiffMetadata{Dirty: roaring.BitmapOf(0, 1, 2, 3, 4), Empty: roaring.BitmapOf(5), BlockSize: pageSize}
	cache := NewCacheFromMemfdAsyncSkipUnchanged(ctx, baseView{data: parent}, pageSize, t.TempDir()+"/cache", memfd, input, metaOut)
	// The work is detached from the request context.
	cancel()
	t.Cleanup(func() { _ = cache.Close() })

	assert.Equal(t, pageSize, cache.BlockSize())

	meta, err := metaOut.WaitWithContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []uint32{0, 2, 4}, meta.Dirty.ToArray())
	assert.Equal(t, []uint32{5}, meta.Empty.ToArray())
	assert.Equal(t, []uint32{0, 1, 2, 3, 4}, input.Dirty.ToArray(), "the input is not modified")

	size, err := cache.Size()
	require.NoError(t, err)
	assert.Equal(t, 3*pageSize, size)

	for i, srcBlock := range []int64{0, 2, 4} {
		got := make([]byte, pageSize)
		_, err := cache.ReadAt(got, int64(i)*pageSize)
		require.NoError(t, err)
		require.Equal(t, data[srcBlock*pageSize:(srcBlock+1)*pageSize], got)
	}
}

func TestSpliceCopyWritesAtOffset(t *testing.T) {
	t.Parallel()

	const off = 4096
	src := make([]byte, 3*splicePipeSize+12345)
	_, err := rand.Read(src)
	require.NoError(t, err)

	f, err := os.CreateTemp(t.TempDir(), "splice")
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Truncate(off+int64(len(src))+off))

	require.NoError(t, spliceCopy(f, src, off))

	got := make([]byte, len(src)+2*off)
	_, err = f.ReadAt(got, 0)
	require.NoError(t, err)
	assert.Equal(t, make([]byte, off), got[:off], "bytes before the offset must stay untouched")
	assert.True(t, bytes.Equal(src, got[off:off+len(src)]), "spliced bytes differ from the source")
	assert.Equal(t, make([]byte, off), got[off+len(src):], "bytes after the copy must stay untouched")
}

func TestSpliceAllowedHonoursTheBound(t *testing.T) {
	oldSplice, oldMax := memfdCopySplice, memfdCopySpliceMax
	t.Cleanup(func() { memfdCopySplice, memfdCopySpliceMax = oldSplice, oldMax })

	memfdCopySplice, memfdCopySpliceMax = false, 0
	assert.False(t, spliceAllowed(1), "splice is off")

	memfdCopySplice, memfdCopySpliceMax = true, 0
	assert.True(t, spliceAllowed(100), "no bound")

	memfdCopySplice, memfdCopySpliceMax = true, 8
	assert.True(t, spliceAllowed(8))
	assert.False(t, spliceAllowed(9))
}
