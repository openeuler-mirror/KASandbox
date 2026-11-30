package block

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testSkipSlots is newSkipSlots on a node whose huge page pool is never short.
func testSkipSlots(global, urgentPool chan struct{}, urgent <-chan struct{}) *skipSlots {
	s := newSkipSlots(global, urgentPool, urgent)
	if s != nil {
		s.short = func() bool { return false }
	}

	return s
}

func TestSkipSlotsPerExport(t *testing.T) {
	t.Parallel()

	for n, want := range map[int]int{1: 2, 4: 2, 8: 2, 12: 3, 16: 4, 64: 4} {
		assert.Equal(t, want, skipSlotsPerExport(make(chan struct{}, n)), "%d slots", n)
	}
	assert.Nil(t, newSkipSlots(nil, nil, nil))
	assert.Nil(t, newSkipUrgentSlots(nil))
	assert.Equal(t, 16, cap(newSkipUrgentSlots(make(chan struct{}, 16))))
}

// One export holds at most its share of the slots, however many are free.
func TestSkipUnchangedBlocksHoldAtMostTheExportsShare(t *testing.T) {
	t.Parallel()

	const blockSize = 4096
	const blocks = 32
	base := make([]byte, blocks*blockSize)
	guest := append([]byte(nil), base...)
	dirty := roaring.New()
	dirty.AddRange(0, blocks)

	slots := make(chan struct{}, 16)
	cb := &countingBase{baseView: baseView{data: base}, delay: 2 * time.Millisecond}
	kept := skipUnchangedBlocks(t.Context(), sliceView(guest), cb, dirty, blockSize, testSkipSlots(slots, nil, nil))

	assert.True(t, kept.IsEmpty(), "every block is unchanged")
	assert.LessOrEqual(t, cb.peak.Load(), int64(4), "a quarter of 16 slots")
	assert.Empty(t, slots)
}

// A comparison that waits too long for a slot gives up: the blocks it did not
// compare stay dirty, and the export goes on to copy them.
func TestSkipUnchangedBlocksGiveUpAfterTheSlotWait(t *testing.T) {
	t.Parallel()

	const blockSize = 4096
	base := make([]byte, 4*blockSize)
	guest := append([]byte(nil), base...)

	slots := make(chan struct{}, 1)
	slots <- struct{}{} // every slot taken, for good
	s := testSkipSlots(slots, nil, nil)
	s.maxWait = 30 * time.Millisecond

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	start := time.Now()
	kept := skipUnchangedBlocks(ctx, sliceView(guest), baseView{data: base}, roaring.BitmapOf(0, 1, 2, 3), blockSize, s)
	require.NoError(t, ctx.Err(), "it gave up before ctx ended")
	assert.Less(t, time.Since(start), 2*time.Second, "one wait, not one per block")
	assert.Equal(t, []uint32{0, 1, 2, 3}, kept.ToArray())
	assert.Equal(t, "slot wait", s.gaveUpReason())
	assert.Len(t, slots, 1, "no slot was taken")
	assert.Empty(t, s.mine)
}

// While the huge page pool is short a comparison does not queue at all.
func TestSkipUnchangedBlocksDoNotQueueWhileHugePagesAreShort(t *testing.T) {
	t.Parallel()

	const blockSize = 4096
	base := make([]byte, 2*blockSize)
	guest := append([]byte(nil), base...)

	// Free slots are still used: one for each of the two workers, so that
	// neither has to wait.
	free := make(chan struct{}, 2)
	s := testSkipSlots(free, nil, nil)
	s.short = func() bool { return true }
	assert.True(t, skipUnchangedBlocks(t.Context(), sliceView(guest), baseView{data: base}, roaring.BitmapOf(0, 1), blockSize, s).IsEmpty())
	assert.Empty(t, s.gaveUpReason())

	full := make(chan struct{}, 1)
	full <- struct{}{}
	s = testSkipSlots(full, nil, nil)
	s.short = func() bool { return true }
	s.maxWait = time.Hour
	kept := skipUnchangedBlocks(t.Context(), sliceView(guest), baseView{data: base}, roaring.BitmapOf(0, 1), blockSize, s)
	assert.Equal(t, []uint32{0, 1}, kept.ToArray())
	assert.Equal(t, "huge pages short", s.gaveUpReason())
}

// Expedited comparisons leave the shared slots for a pool of their own, which
// is bounded too.
func TestExpeditedComparisonsAreBounded(t *testing.T) {
	t.Parallel()

	urgent := make(chan struct{})
	close(urgent)
	global := make(chan struct{}, 1)
	global <- struct{}{}
	pool := make(chan struct{}, 2)

	var inflight, peak atomic.Int64
	compare := func() bool {
		n := inflight.Add(1)
		for {
			m := peak.Load()
			if n <= m || peak.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		inflight.Add(-1)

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
	assert.LessOrEqual(t, peak.Load(), int64(2))
	assert.Empty(t, pool)
	assert.Len(t, global, 1, "no shared slot was taken")

	// A full pool of its own makes it wait; it gives up only with ctx.
	pool <- struct{}{}
	pool <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	assert.False(t, compareBlockBounded(ctx, testSkipSlots(global, pool, urgent), compare))
}

func TestHugePagesShortIn(t *testing.T) {
	t.Parallel()

	const meminfo = "MemTotal: 1000 kB\nHugePages_Total:   %d\nHugePages_Free:    %d\nHugePages_Rsvd:    %d\nHugepagesize: 2048 kB\n"
	for _, tc := range []struct {
		total, free, rsvd int
		short             bool
	}{
		{0, 0, 0, false},
		{1000, 1000, 0, false},
		{1000, 100, 0, false},
		{1000, 99, 0, true},
		{1000, 500, 450, true},
		{1000, 500, 400, false},
	} {
		got := hugePagesShortIn(fmt.Sprintf(meminfo, tc.total, tc.free, tc.rsvd))
		assert.Equal(t, tc.short, got, "%+v", tc)
	}
	assert.False(t, hugePagesShortIn(""), "no meminfo")
}
