package block

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
)

// skipUnchangedWorkers is the number of dirty blocks compared at once.
const skipUnchangedWorkers = 8

// skipUnchangedChunk is how much of a block is read from base and compared at
// a time. Most dirty blocks did change, and the comparison stops at the first
// chunk that differs instead of copying the whole block out of base.
const skipUnchangedChunk = 256 << 10

// skipBlockSlots, set by E2B_SKIP_UNCHANGED_MAX_BLOCKS=N with N > 0, lets at
// most N blocks be compared at once across the background comparisons of the
// process (SkipUnchangedBlocksInBackground, run by the async exports after the
// pause has returned). Each export keeps its skipUnchangedWorkers workers, so
// a lone pause is not slowed, but with many pauses in flight their background
// comparisons otherwise run several hundred goroutines at once and take the
// Ps the pauses themselves need (stopping the sandbox, closing the rootfs).
// The synchronous comparison of an in-place snapshot is not bounded: it holds
// the paused VM, and queueing it behind other exports would lengthen the
// pause. Nil when the switch is off: no bound, as before.
var skipBlockSlots = newSkipBlockSlots(os.Getenv("E2B_SKIP_UNCHANGED_MAX_BLOCKS"))

func newSkipBlockSlots(v string) chan struct{} {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return nil
	}

	return make(chan struct{}, n)
}

// compareBlockBounded runs compare once a slot of slots is free; with slots
// nil it runs compare at once. Once urgent is closed (a resume waits for this
// export, see MemfdCache.Expedite) compare runs without a slot, also when it
// was already waiting for one; a nil urgent never closes. It returns false
// without running compare if ctx ends first, so the block stays dirty. The
// slot is given back even if compare panics.
func compareBlockBounded(ctx context.Context, slots chan struct{}, urgent <-chan struct{}, compare func() bool) bool {
	if slots == nil {
		return compare()
	}

	select {
	case <-urgent:
		return compare()
	default:
	}

	select {
	case slots <- struct{}{}:
	case <-urgent:
		return compare()
	case <-ctx.Done():
		return false
	}
	defer func() { <-slots }()

	return compare()
}

var skipUnchangedBufs = sync.Pool{New: func() any {
	b := make([]byte, skipUnchangedChunk)

	return &b
}}

// guestView is the guest memory as the export reads it, e.g. Memfd.
type guestView interface {
	Slice(offset, size int64) ([]byte, error)
}

// baseReader is the memory the sandbox was resumed from. It is read into a
// buffer and not sliced: ReadAt recovers memory faults and keeps the device
// open while it reads, a zero-copy slice of it does neither.
type baseReader interface {
	ReadAt(ctx context.Context, p []byte, off int64) (int, error)
}

// SkipUnchangedBlocks returns the dirty blocks whose content in guest differs
// from the same block of base, the memory the sandbox was resumed from.
// Without write protection every page the guest touched counts as dirty, also
// when it was only read, such as a prefetched page; such blocks need no copy,
// and the diff inherits them from base. A block that cannot be read from
// either side, also through a memory fault, stays dirty. dirty is not modified.
func SkipUnchangedBlocks(ctx context.Context, guest guestView, base baseReader, dirty *roaring.Bitmap, blockSize int64) *roaring.Bitmap {
	return skipUnchangedBlocks(ctx, guest, base, dirty, blockSize, nil, nil)
}

// SkipUnchangedBlocksInBackground is SkipUnchangedBlocks for a comparison
// that runs after the pause has returned; it shares skipBlockSlots with the
// other background comparisons of the process until urgent is closed, from
// then on it compares without them.
func SkipUnchangedBlocksInBackground(ctx context.Context, guest guestView, base baseReader, dirty *roaring.Bitmap, blockSize int64, urgent <-chan struct{}) *roaring.Bitmap {
	return skipUnchangedBlocks(ctx, guest, base, dirty, blockSize, skipBlockSlots, urgent)
}

func skipUnchangedBlocks(ctx context.Context, guest guestView, base baseReader, dirty *roaring.Bitmap, blockSize int64, slots chan struct{}, urgent <-chan struct{}) *roaring.Bitmap {
	start := time.Now()
	blocks := dirty.ToArray()
	kept := dirty.Clone()
	if len(blocks) == 0 || blockSize <= 0 {
		return kept
	}

	unchanged := make([]bool, len(blocks))
	workers := min(skipUnchangedWorkers, len(blocks))

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			defer numaspread.Pin(ctx)()
			buf := skipUnchangedBufs.Get().(*[]byte)
			defer skipUnchangedBufs.Put(buf)

			for j := w; j < len(blocks); j += workers {
				if ctx.Err() != nil {
					return
				}
				unchanged[j] = compareBlockBounded(ctx, slots, urgent, func() bool {
					return blockUnchanged(ctx, guest, base, *buf, int64(blocks[j])*blockSize, blockSize)
				})
			}
		})
	}
	wg.Wait()

	skipped := 0
	for j, b := range blocks {
		if unchanged[j] {
			kept.Remove(b)
			skipped++
		}
	}

	logger.L().Info(ctx, "memfd export skipped unchanged blocks",
		zap.Int("dirty_blocks", len(blocks)),
		zap.Int("skipped_blocks", skipped),
		zap.Duration("duration", time.Since(start)))

	return kept
}

// blockUnchanged reports whether the block at off reads the same from guest
// and base: against the mirror when base has one ready, otherwise reading base
// len(buf) bytes at a time.
func blockUnchanged(ctx context.Context, guest guestView, base baseReader, buf []byte, off, blockSize int64) bool {
	if v, ok := base.(mirrorViewer); ok {
		if prev, ok := v.mirrorSlice(off, blockSize); ok {
			return sameAsGuest(ctx, guest, off, prev)
		}
	}

	for done := int64(0); done < blockSize; {
		chunk := buf[:min(int64(len(buf)), blockSize-done)]
		n, err := base.ReadAt(ctx, chunk, off+done)
		if err != nil || n != len(chunk) {
			return false
		}

		if !sameAsGuest(ctx, guest, off+done, chunk) {
			return false
		}
		done += int64(len(chunk))
	}

	return true
}

// sameAsGuest reports whether guest holds prev at off. SetPanicOnFault is per
// goroutine, so each worker guards its own reads of the guest mapping.
func sameAsGuest(ctx context.Context, guest guestView, off int64, prev []byte) bool {
	same := false
	err := RunFaultSafe(ctx, func() error {
		cur, err := guest.Slice(off, int64(len(prev)))
		if err != nil {
			return err
		}
		same = bytes.Equal(cur, prev)

		return nil
	})

	return err == nil && same
}
