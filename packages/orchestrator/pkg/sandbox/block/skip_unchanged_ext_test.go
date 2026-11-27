package block

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sliceView []byte

func (v sliceView) Slice(off, size int64) ([]byte, error) {
	if off+size > int64(len(v)) {
		return nil, errors.New("out of range")
	}

	return v[off : off+size], nil
}

type baseView struct {
	data    []byte
	missing map[int64]bool
}

func (b baseView) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	if b.missing[off] || off+int64(len(p)) > int64(len(b.data)) {
		return 0, errors.New("not readable")
	}

	return copy(p, b.data[off:]), nil
}

func TestSkipUnchangedBlocks(t *testing.T) {
	const blockSize = 4096
	const blocks = 6

	base := make([]byte, blocks*blockSize)
	for i := range base {
		base[i] = byte(i / blockSize)
	}
	guest := append([]byte(nil), base...)
	// Block 1 and 4 changed, block 3 is unchanged but cannot be read from the base.
	guest[1*blockSize+7] ^= 0xff
	guest[5*blockSize-1] ^= 0xff

	dirty := roaring.BitmapOf(0, 1, 2, 3, 4)
	kept := SkipUnchangedBlocks(context.Background(), sliceView(guest),
		baseView{data: base, missing: map[int64]bool{3 * blockSize: true}}, dirty, blockSize)

	require.Equal(t, []uint32{1, 3, 4}, kept.ToArray())
	assert.Equal(t, []uint32{0, 1, 2, 3, 4}, dirty.ToArray(), "the input is not modified")
}

func TestSkipUnchangedBlocksKeepsFaultingBlocks(t *testing.T) {
	// The second page of guest raises SIGBUS when read.
	guest, _ := truncatedSource(t)
	pageSize := int64(os.Getpagesize())

	base := make([]byte, len(guest))
	kept := SkipUnchangedBlocks(context.Background(), sliceView(guest),
		baseView{data: base}, roaring.BitmapOf(0, 1), pageSize)

	require.Equal(t, []uint32{1}, kept.ToArray())
}

func TestSkipUnchangedBlocksComparesInChunks(t *testing.T) {
	const blockSize = 4 * skipUnchangedChunk

	base := make([]byte, 3*blockSize)
	for i := range base {
		base[i] = byte(i * 7)
	}
	guest := append([]byte(nil), base...)
	// Block 1 differs only in its last chunk, block 2 only in its first.
	guest[2*blockSize-1] ^= 0xff
	guest[2*blockSize] ^= 0xff

	kept := SkipUnchangedBlocks(context.Background(), sliceView(guest),
		baseView{data: base}, roaring.BitmapOf(0, 1, 2), blockSize)

	require.Equal(t, []uint32{1, 2}, kept.ToArray())
}
