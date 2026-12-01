package block

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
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

// skipSlotMaxWait is how long a background comparison waits for a slot of
// skipBlockSlots before it gives up comparing: the blocks it has not compared
// yet stay dirty and are copied. The export holds the sandbox's guest memory
// in the huge page pool until it ends, so a comparison queued behind other
// exports must not keep it.
var skipSlotMaxWait = 2 * time.Second

// skipUrgentSlots bounds the comparisons that left skipBlockSlots because a
// resume waits for their export (MemfdCache.Expedite) to as many again, so
// that a burst of such resumes cannot run unbounded comparisons; nil when
// skipBlockSlots is nil.
var skipUrgentSlots = newSkipUrgentSlots(skipBlockSlots)

func newSkipUrgentSlots(global chan struct{}) chan struct{} {
	if global == nil {
		return nil
	}

	return make(chan struct{}, cap(global))
}

// skipSlotsPerExport is how many slots of global one export may hold at once:
// a quarter of them, at least 2 and at most 4. Each export has
// skipUnchangedWorkers workers, so one export used to hold half of 16 slots.
func skipSlotsPerExport(global chan struct{}) int {
	return min(max(2, cap(global)/4), 4)
}

// skipSlots is how one background comparison takes its slots: one of its own
// (skipSlotsPerExport) and one of global per block, or one of urgentPool once
// urgent is closed. It gives up comparing once a slot of global did not come
// within skipSlotMaxWait, or did not come at once while the huge page pool is
// short.
type skipSlots struct {
	global     chan struct{}
	urgentPool chan struct{}
	mine       chan struct{}
	urgent     <-chan struct{}
	maxWait    time.Duration // skipSlotMaxWait
	short      func() bool   // hugePagesShort
	gaveUp     atomic.Pointer[string]
}

// newSkipSlots returns the slots of one background comparison; nil when global
// is nil, and then every comparison runs at once.
func newSkipSlots(global, urgentPool chan struct{}, urgent <-chan struct{}) *skipSlots {
	if global == nil {
		return nil
	}

	return &skipSlots{
		global:     global,
		urgentPool: urgentPool,
		mine:       make(chan struct{}, skipSlotsPerExport(global)),
		urgent:     urgent,
		maxWait:    skipSlotMaxWait,
		short:      hugePagesShort,
	}
}

// giveUp stops the comparisons of the export that are not running yet.
func (s *skipSlots) giveUp(reason string) {
	s.gaveUp.CompareAndSwap(nil, &reason)
}

// gaveUpReason is why the export stopped comparing, or "".
func (s *skipSlots) gaveUpReason() string {
	if s == nil {
		return ""
	}
	if r := s.gaveUp.Load(); r != nil {
		return *r
	}

	return ""
}

// compareBlockBounded runs compare once the export has a slot for it and
// reports its result. With s nil it runs compare at once. Once urgent is
// closed (a resume waits for this export) compare takes a slot of urgentPool
// instead, also when it was already waiting, and never gives up. It returns
// false without running compare when ctx ends or the export gave up, so the
// block stays dirty. The slots are given back even if compare panics.
func compareBlockBounded(ctx context.Context, s *skipSlots, compare func() bool) bool {
	if s == nil {
		return compare()
	}
	if s.gaveUp.Load() != nil {
		return false
	}

	select {
	case <-s.urgent:
		return s.compareUrgent(ctx, compare)
	default:
	}

	select {
	case s.mine <- struct{}{}:
	case <-s.urgent:
		return s.compareUrgent(ctx, compare)
	case <-ctx.Done():
		return false
	}
	defer func() { <-s.mine }()

	select {
	case s.global <- struct{}{}:
	default:
		if s.short() {
			s.giveUp("huge pages short")

			return false
		}
		wait := time.NewTimer(s.maxWait)
		defer wait.Stop()
		select {
		case s.global <- struct{}{}:
		case <-s.urgent:
			return s.compareUrgent(ctx, compare)
		case <-wait.C:
			s.giveUp("slot wait")

			return false
		case <-ctx.Done():
			return false
		}
	}
	defer func() { <-s.global }()

	return compare()
}

func (s *skipSlots) compareUrgent(ctx context.Context, compare func() bool) bool {
	if s.urgentPool == nil {
		return compare()
	}
	select {
	case s.urgentPool <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	defer func() { <-s.urgentPool }()

	return compare()
}

// hugePagesShort reports whether less than a tenth of the node's huge page
// pool is free and unreserved, read at most every hugePagesCheckEvery.
var hugePagesShort = func() bool {
	now := time.Since(hugePagesCheckBase)
	if last := time.Duration(hugePagesCheckedAt.Load()); last != 0 && now-last < hugePagesCheckEvery {
		return hugePagesWasShort.Load()
	}
	short := hugePagesShortIn(readMeminfo())
	hugePagesWasShort.Store(short)
	hugePagesCheckedAt.Store(int64(now))

	return short
}

const hugePagesCheckEvery = time.Second

var (
	hugePagesCheckBase = time.Now()
	hugePagesCheckedAt atomic.Int64
	hugePagesWasShort  atomic.Bool
)

func readMeminfo() string {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return ""
	}

	return string(data)
}

// hugePagesShortIn reports, for the contents of /proc/meminfo, whether the
// free huge pages less the reserved ones are under a tenth of the pool; false
// without a pool.
func hugePagesShortIn(meminfo string) bool {
	var total, free, rsvd int64
	for _, line := range strings.Split(meminfo, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			continue
		}
		switch name {
		case "HugePages_Total":
			total = n
		case "HugePages_Free":
			free = n
		case "HugePages_Rsvd":
			rsvd = n
		}
	}
	if total <= 0 {
		return false
	}

	return (free-rsvd)*10 < total
}

// orchestrator.block.limiter{name,state} reports the bounds of the memory
// export that are on, as used and limit: the comparison slots of
// E2B_SKIP_UNCHANGED_MAX_BLOCKS (compare) and those of the expedited
// comparisons (compare_expedited), and the exports in flight against
// E2B_MEMFD_COPY_SPLICE_MAX (splice_exports). A bound that stays at its limit
// is what makes exports, and the huge pages they hold, wait.
var _ = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block").
	Int64ObservableGauge("orchestrator.block.limiter",
		metric.WithDescription("Bounds of the memory export: used and limit, by name"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			observe := func(name string, used, limit int64) {
				o.Observe(used, metric.WithAttributes(attribute.String("name", name), attribute.String("state", "used")))
				o.Observe(limit, metric.WithAttributes(attribute.String("name", name), attribute.String("state", "limit")))
			}
			if skipBlockSlots != nil {
				observe("compare", int64(len(skipBlockSlots)), int64(cap(skipBlockSlots)))
			}
			if skipUrgentSlots != nil {
				observe("compare_expedited", int64(len(skipUrgentSlots)), int64(cap(skipUrgentSlots)))
			}
			if memfdCopySplice && memfdCopySpliceMax > 0 {
				observe("splice_exports", memfdExportsInFlight.Load(), memfdCopySpliceMax)
			}

			return nil
		})))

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
	return skipUnchangedBlocks(ctx, guest, base, dirty, blockSize, nil)
}

// SkipUnchangedBlocksInBackground is SkipUnchangedBlocks for a comparison
// that runs after the pause has returned; it shares skipBlockSlots with the
// other background comparisons of the process, at most skipSlotsPerExport of
// them at once, until urgent is closed, from then on it shares skipUrgentSlots
// with the other expedited ones. It gives up comparing, leaving the rest of
// the blocks dirty, when it would queue for a slot too long or while the huge
// page pool is short (skipSlots).
func SkipUnchangedBlocksInBackground(ctx context.Context, guest guestView, base baseReader, dirty *roaring.Bitmap, blockSize int64, urgent <-chan struct{}) *roaring.Bitmap {
	return skipUnchangedBlocks(ctx, guest, base, dirty, blockSize, newSkipSlots(skipBlockSlots, skipUrgentSlots, urgent))
}

func skipUnchangedBlocks(ctx context.Context, guest guestView, base baseReader, dirty *roaring.Bitmap, blockSize int64, slots *skipSlots) *roaring.Bitmap {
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
				unchanged[j] = compareBlockBounded(ctx, slots, func() bool {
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

	if reason := slots.gaveUpReason(); reason != "" {
		fallback.Note(ctx, "block.skip_unchanged", strings.ReplaceAll(reason, " ", "_"))
	}
	logger.L().Info(ctx, "memfd export skipped unchanged blocks",
		zap.Int("dirty_blocks", len(blocks)),
		zap.Int("skipped_blocks", skipped),
		zap.String("gave_up", slots.gaveUpReason()),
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
