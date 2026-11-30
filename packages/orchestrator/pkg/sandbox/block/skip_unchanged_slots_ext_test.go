package block

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingBase is a baseView that records how many ReadAt calls run at once.
type countingBase struct {
	baseView
	inflight, peak atomic.Int64
	delay          time.Duration
}

func (b *countingBase) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	n := b.inflight.Add(1)
	for {
		m := b.peak.Load()
		if n <= m || b.peak.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(b.delay)
	defer b.inflight.Add(-1)

	return b.baseView.ReadAt(ctx, p, off)
}

func TestNewSkipBlockSlots(t *testing.T) {
	t.Parallel()

	for _, v := range []string{"", "0", "-3", "x"} {
		assert.Nil(t, newSkipBlockSlots(v), "%q", v)
	}
	assert.Equal(t, 16, cap(newSkipBlockSlots("16")))
}

func TestSkipUnchangedBlocksBoundedAcrossExports(t *testing.T) {
	t.Parallel()

	const blockSize = 4096
	const blocks = 24
	base := make([]byte, blocks*blockSize)
	for i := range base {
		base[i] = byte(i / blockSize)
	}
	guest := append([]byte(nil), base...)
	guest[5*blockSize] ^= 0xff // block 5 changed, the rest did not

	dirty := roaring.New()
	dirty.AddRange(0, blocks)

	slots := make(chan struct{}, 2)
	cb := &countingBase{baseView: baseView{data: base}, delay: time.Millisecond}

	// Four exports at once, eight workers each, share two slots.
	var wg sync.WaitGroup
	results := make([][]uint32, 4)
	for i := range results {
		wg.Go(func() {
			results[i] = skipUnchangedBlocks(context.Background(), sliceView(guest), cb, dirty, blockSize, testSkipSlots(slots, nil, nil)).ToArray()
		})
	}
	wg.Wait()

	for _, r := range results {
		assert.Equal(t, []uint32{5}, r, "the bound does not change the result")
	}
	assert.LessOrEqual(t, cb.peak.Load(), int64(2), "at most two blocks compared at once")
	assert.Empty(t, slots, "every slot is given back")
}

func TestSkipUnchangedBlocksBoundedStopsOnCancel(t *testing.T) {
	t.Parallel()

	const blockSize = 4096
	base := make([]byte, 4*blockSize)
	guest := append([]byte(nil), base...)

	// The only slot is taken, so no comparison can start until ctx ends.
	slots := make(chan struct{}, 1)
	slots <- struct{}{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan []uint32, 1)
	go func() {
		done <- skipUnchangedBlocks(ctx, sliceView(guest), baseView{data: base}, roaring.BitmapOf(0, 1, 2, 3), blockSize, testSkipSlots(slots, nil, nil)).ToArray()
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case kept := <-done:
		assert.Equal(t, []uint32{0, 1, 2, 3}, kept, "blocks not compared stay dirty")
	case <-time.After(5 * time.Second):
		t.Fatal("the export did not stop after ctx was cancelled")
	}

	<-slots
	assert.Empty(t, slots, "no slot is left taken")
}

// Not parallel: it swaps the process-wide slots and puts them back.
func TestSkipUnchangedBlocksBoundOnlyInBackground(t *testing.T) { //nolint:paralleltest // swaps skipBlockSlots
	const blockSize = 4096
	base := make([]byte, 3*blockSize)
	guest := append([]byte(nil), base...)
	guest[blockSize] ^= 0xff // block 1 changed

	saved := skipBlockSlots
	t.Cleanup(func() { skipBlockSlots = saved })
	skipBlockSlots = make(chan struct{}, 1)
	skipBlockSlots <- struct{}{} // every slot taken

	// The synchronous comparison (in-place snapshot, VM paused) does not wait.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	kept := SkipUnchangedBlocks(ctx, sliceView(guest), baseView{data: base}, roaring.BitmapOf(0, 1, 2), blockSize)
	require.NoError(t, ctx.Err(), "the synchronous comparison must not wait for a slot")
	assert.Equal(t, []uint32{1}, kept.ToArray())

	// The background one waits for a slot; cancelled, its blocks stay dirty.
	bctx, bcancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer bcancel()
	kept = SkipUnchangedBlocksInBackground(bctx, sliceView(guest), baseView{data: base}, roaring.BitmapOf(0, 1, 2), blockSize, nil)
	assert.Equal(t, []uint32{0, 1, 2}, kept.ToArray())

	<-skipBlockSlots
	assert.Empty(t, skipBlockSlots)
}

func TestCompareBlockBoundedGivesBackSlotOnPanic(t *testing.T) {
	t.Parallel()

	slots := make(chan struct{}, 1)
	require.Panics(t, func() {
		compareBlockBounded(context.Background(), testSkipSlots(slots, nil, nil), func() bool { panic("compare failed") })
	})
	assert.Empty(t, slots)

	assert.True(t, compareBlockBounded(context.Background(), nil, func() bool { return true }), "nil slots run at once")
}

func TestCompareBlockBoundedUrgentSkipsSlots(t *testing.T) {
	t.Parallel()

	slots := make(chan struct{}, 1)
	slots <- struct{}{} // every slot taken
	urgent := make(chan struct{})
	close(urgent)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	assert.True(t, compareBlockBounded(ctx, testSkipSlots(slots, nil, urgent), func() bool { return true }))
	require.NoError(t, ctx.Err(), "an urgent comparison must not wait for a slot")
	assert.Len(t, slots, 1, "an urgent comparison takes no slot of the shared ones")
}

func TestSkipUnchangedBlocksExpeditedWhileWaiting(t *testing.T) {
	t.Parallel()

	const blockSize = 4096
	base := make([]byte, 4*blockSize)
	guest := append([]byte(nil), base...)
	guest[2*blockSize] ^= 0xff // block 2 changed

	slots := make(chan struct{}, 1)
	slots <- struct{}{} // every slot taken: the comparison queues
	urgent := make(chan struct{})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan []uint32, 1)
	go func() {
		done <- skipUnchangedBlocks(ctx, sliceView(guest), baseView{data: base}, roaring.BitmapOf(0, 1, 2, 3), blockSize, testSkipSlots(slots, nil, urgent)).ToArray()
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

	m := &MemfdCache{memfdCacheExt: memfdCacheExt{urgent: make(chan struct{})}}
	m.Expedite()
	m.Expedite() // a second call must not close the channel again
	select {
	case <-m.urgent:
	default:
		t.Fatal("Expedite did not close urgent")
	}
}
