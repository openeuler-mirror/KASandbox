package block

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const skipTestBlock = 4096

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

func (b baseView) Slice(_ context.Context, off, length int64) ([]byte, error) {
	if b.missing[off] || off+length > int64(len(b.data)) {
		return nil, errors.New("not readable")
	}

	return b.data[off : off+length], nil
}

// testMemory returns the base memory of blocks blocks, each filled with its number, and a guest copy whose changed
// blocks differ in their first byte.
func testMemory(blocks int, changed ...int) (sliceView, baseView) {
	base := make([]byte, blocks*skipTestBlock)
	for i := range base {
		base[i] = byte(i / skipTestBlock)
	}
	guest := append([]byte(nil), base...)
	for _, b := range changed {
		guest[b*skipTestBlock] ^= 0xff
	}

	return guest, baseView{data: base}
}

// peak records the most calls of run at once.
type peak struct{ inflight, top atomic.Int64 }

func (p *peak) run(delay time.Duration) {
	n := p.inflight.Add(1)
	for {
		m := p.top.Load()
		if n <= m || p.top.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(delay)
	p.inflight.Add(-1)
}

type countingBase struct {
	baseView
	peak

	delay time.Duration
}

func (b *countingBase) Slice(ctx context.Context, off, length int64) ([]byte, error) {
	b.run(b.delay)

	return b.baseView.Slice(ctx, off, length)
}

func testSkipSlots(global, urgentPool chan struct{}, urgent <-chan struct{}) *skipSlots {
	s := newSkipSlots(global, urgentPool, urgent)
	if s != nil {
		s.short = func() bool { return false }
	}

	return s
}

func TestSkipUnchangedBlocks(t *testing.T) {
	guest, base := testMemory(6)
	// Block 1 and 4 changed, block 3 is unchanged but cannot be read from the base.
	guest[1*skipTestBlock+7] ^= 0xff
	guest[5*skipTestBlock-1] ^= 0xff
	base.missing = map[int64]bool{3 * skipTestBlock: true}
	dirty := roaring.BitmapOf(0, 1, 2, 3, 4)
	kept := SkipUnchangedBlocks(t.Context(), guest, base, dirty, skipTestBlock)
	require.Equal(t, []uint32{1, 3, 4}, kept.ToArray())
	assert.Equal(t, []uint32{0, 1, 2, 3, 4}, dirty.ToArray(), "the input is not modified")
}

// truncatedSource maps two pages of a file and shrinks it to one, so reading the second page raises SIGBUS.
func truncatedSource(t *testing.T) []byte {
	t.Helper()
	size := 2 * os.Getpagesize()
	f, err := os.CreateTemp(t.TempDir(), "source")
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	require.NoError(t, f.Truncate(int64(size)))
	src, err := unix.Mmap(int(f.Fd()), 0, size, unix.PROT_READ, unix.MAP_SHARED)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Munmap(src) })
	require.NoError(t, f.Truncate(int64(os.Getpagesize())))

	return src
}

func TestSkipUnchangedBlocksKeepsFaultingBlocks(t *testing.T) {
	guest := truncatedSource(t)
	pageSize := int64(os.Getpagesize())
	base := make([]byte, len(guest))
	kept := SkipUnchangedBlocks(t.Context(), sliceView(guest), baseView{data: base}, roaring.BitmapOf(0, 1), pageSize)
	require.Equal(t, []uint32{1}, kept.ToArray())
	// The same when the base is what cannot be read.
	kept = SkipUnchangedBlocks(t.Context(), sliceView(base), baseView{data: guest}, roaring.BitmapOf(0, 1), pageSize)
	require.Equal(t, []uint32{1}, kept.ToArray())
}

func TestSkipUnchangedBlocksKeepsBlocksOfAClosedBase(t *testing.T) {
	const blockSize = 64 << 10
	cache, err := NewCache(2*blockSize, blockSize, t.TempDir()+"/base", true)
	require.NoError(t, err)
	view, err := cache.Slice(0, 2*blockSize)
	require.NoError(t, err)
	guest := make([]byte, 2*blockSize)
	all := roaring.BitmapOf(0, 1)
	require.True(t, SkipUnchangedBlocks(t.Context(), sliceView(guest), baseView{data: view}, all, blockSize).IsEmpty())
	// The comparison still holds the view when the cache is closed: nothing may be taken for unchanged.
	require.NoError(t, cache.Close())
	require.Equal(t, []uint32{0, 1}, SkipUnchangedBlocks(t.Context(), sliceView(guest), baseView{data: view}, all, blockSize).ToArray())
}

func TestSkipUnchangedBlocksBoundedAcrossExports(t *testing.T) {
	t.Parallel()
	const blocks = 24
	guest, base := testMemory(blocks, 5)
	dirty := roaring.New()
	dirty.AddRange(0, blocks)
	slots := make(chan struct{}, 2)
	cb := &countingBase{baseView: base, delay: time.Millisecond}
	var wg sync.WaitGroup
	results := make([][]uint32, 4)
	for i := range results {
		wg.Go(func() {
			results[i] = skipUnchangedBlocks(t.Context(), guest, cb, dirty, skipTestBlock, testSkipSlots(slots, nil, nil)).ToArray()
		})
	}
	wg.Wait()
	for _, r := range results {
		assert.Equal(t, []uint32{5}, r, "the bound does not change the result")
	}
	assert.LessOrEqual(t, cb.top.Load(), int64(2), "at most two blocks compared at once")
	assert.Empty(t, slots, "every slot is given back")
}

func TestSkipUnchangedBlocksWithoutASlot(t *testing.T) {
	t.Parallel()
	guest, base := testMemory(4)
	all := roaring.BitmapOf(0, 1, 2, 3)
	slots := make(chan struct{}, 1)
	slots <- struct{}{} // every slot taken, for good
	// ctx ends while the comparison waits for a slot.
	s := testSkipSlots(slots, nil, nil)
	s.maxWait = time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	kept := skipUnchangedBlocks(ctx, guest, base, all, skipTestBlock, s)
	assert.Equal(t, []uint32{0, 1, 2, 3}, kept.ToArray(), "blocks not compared stay dirty")
	assert.Empty(t, s.gaveUpReason())
	// The export gives up after maxWait, once for all its blocks.
	s = testSkipSlots(slots, nil, nil)
	s.maxWait = 30 * time.Millisecond
	start := time.Now()
	kept = skipUnchangedBlocks(t.Context(), guest, base, all, skipTestBlock, s)
	assert.Less(t, time.Since(start), 2*time.Second, "one wait, not one per block")
	assert.Equal(t, []uint32{0, 1, 2, 3}, kept.ToArray())
	assert.Equal(t, "slot wait", s.gaveUpReason())
	assert.Len(t, slots, 1, "no slot was taken")
	assert.Empty(t, s.mine)
}

func TestSkipUnchangedBlocksBoundOnlyInBackground(t *testing.T) { //nolint:paralleltest // swaps skipBlockSlots
	guest, base := testMemory(3, 1)
	saved := skipBlockSlots
	t.Cleanup(func() { skipBlockSlots = saved })
	skipBlockSlots = make(chan struct{}, 1)
	skipBlockSlots <- struct{}{} // every slot taken
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	kept := SkipUnchangedBlocks(ctx, guest, base, roaring.BitmapOf(0, 1, 2), skipTestBlock)
	require.NoError(t, ctx.Err(), "the synchronous comparison must not wait for a slot")
	assert.Equal(t, []uint32{1}, kept.ToArray())
	bctx, bcancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer bcancel()
	kept = skipUnchangedBlocks(bctx, guest, base, roaring.BitmapOf(0, 1, 2), skipTestBlock, newSkipSlots(skipBlockSlots, skipUrgentSlots, nil))
	assert.Equal(t, []uint32{0, 1, 2}, kept.ToArray())
	assert.Len(t, skipBlockSlots, 1)
}

func TestCompareBlockBoundedGivesBackSlotOnPanic(t *testing.T) {
	t.Parallel()
	slots := make(chan struct{}, 1)
	require.Panics(t, func() {
		compareBlockBounded(t.Context(), testSkipSlots(slots, nil, nil), func() bool { panic("compare failed") })
	})
	assert.Empty(t, slots)
	assert.Nil(t, newSkipSlots(nil, nil, nil), "no global bound, no slots")
	assert.True(t, compareBlockBounded(t.Context(), nil, func() bool { return true }), "nil slots run at once")
}

func TestSkipUnchangedBlocksExpeditedWhileWaiting(t *testing.T) {
	t.Parallel()
	guest, base := testMemory(4, 2)
	slots := make(chan struct{}, 1)
	slots <- struct{}{} // every slot taken: the comparison queues
	urgent := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan []uint32, 1)
	go func() {
		done <- skipUnchangedBlocks(ctx, guest, base, roaring.BitmapOf(0, 1, 2, 3), skipTestBlock, testSkipSlots(slots, make(chan struct{}, 1), urgent)).ToArray()
	}()
	select {
	case <-done:
		t.Fatal("the comparison ran although every slot was taken")
	case <-time.After(20 * time.Millisecond):
	}
	close(urgent)
	select {
	case kept := <-done:
		assert.Equal(t, []uint32{2}, kept, "the expedited comparison still leaves out the unchanged blocks")
	case <-time.After(5 * time.Second):
		t.Fatal("the comparison did not go on after it was expedited")
	}
	require.NoError(t, ctx.Err())
	assert.Len(t, slots, 1, "the expedited comparison took no slot")
}

func TestMemfdCacheExpedite(t *testing.T) {
	t.Parallel()
	var nilCache *MemfdCache
	nilCache.Expedite()
	(&MemfdCache{}).Expedite() // no background comparison: nothing to do
	m := &MemfdCache{urgent: make(chan struct{})}
	m.Expedite()
	m.Expedite() // a second call must not close the channel again
	select {
	case <-m.urgent:
	default:
		t.Fatal("Expedite did not close urgent")
	}
}

func TestSkipUnchangedBlocksHoldAtMostTheExportsShare(t *testing.T) {
	t.Parallel()
	const blocks = 32
	guest, base := testMemory(blocks)
	dirty := roaring.New()
	dirty.AddRange(0, blocks)
	slots := make(chan struct{}, 16)
	cb := &countingBase{baseView: base, delay: 2 * time.Millisecond}
	kept := skipUnchangedBlocks(t.Context(), guest, cb, dirty, skipTestBlock, testSkipSlots(slots, nil, nil))
	assert.True(t, kept.IsEmpty(), "every block is unchanged")
	assert.LessOrEqual(t, cb.top.Load(), int64(4), "a quarter of 16 slots")
	assert.Empty(t, slots)
}

func TestSkipUnchangedBlocksDoNotQueueWhileHugePagesAreShort(t *testing.T) {
	t.Parallel()
	guest, base := testMemory(2)
	// One free slot per worker, so neither has to wait.
	free := make(chan struct{}, 2)
	s := testSkipSlots(free, nil, nil)
	s.short = func() bool { return true }
	assert.True(t, skipUnchangedBlocks(t.Context(), guest, base, roaring.BitmapOf(0, 1), skipTestBlock, s).IsEmpty())
	assert.Empty(t, s.gaveUpReason())
	full := make(chan struct{}, 1)
	full <- struct{}{}
	s = testSkipSlots(full, nil, nil)
	s.short = func() bool { return true }
	s.maxWait = time.Hour
	kept := skipUnchangedBlocks(t.Context(), guest, base, roaring.BitmapOf(0, 1), skipTestBlock, s)
	assert.Equal(t, []uint32{0, 1}, kept.ToArray())
	assert.Equal(t, "huge pages short", s.gaveUpReason())
}

func TestExpeditedComparisonsAreBounded(t *testing.T) {
	t.Parallel()
	urgent := make(chan struct{})
	close(urgent)
	global := make(chan struct{}, 1)
	global <- struct{}{} // every shared slot taken
	pool := make(chan struct{}, 2)
	var p peak
	compare := func() bool {
		p.run(5 * time.Millisecond)

		return true
	}
	var wg sync.WaitGroup
	for range 4 {
		s := testSkipSlots(global, pool, urgent)
		for range 4 {
			wg.Go(func() { assert.True(t, compareBlockBounded(t.Context(), s, compare)) })
		}
	}
	wg.Wait()
	assert.LessOrEqual(t, p.top.Load(), int64(2))
	assert.Empty(t, pool)
	assert.Len(t, global, 1, "no shared slot was taken")
	pool <- struct{}{}
	pool <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	assert.False(t, compareBlockBounded(ctx, testSkipSlots(global, pool, urgent), compare))
}

func TestHugePagesShortOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		total, free, rsvd uint64
		short             bool
	}{
		{0, 0, 0, false},
		{1000, 100, 0, false},
		{1000, 99, 0, true},
		{1000, 500, 450, true},
	} {
		assert.Equal(t, tc.short, hugePagesShortOf(tc.total, tc.free, tc.rsvd), "%+v", tc)
	}
}
