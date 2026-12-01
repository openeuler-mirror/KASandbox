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

const skipUnchangedWorkers = 8

// Most dirty blocks did change: comparing in chunks stops at the first that differs instead of copying a whole block.
const skipUnchangedChunk = 256 << 10

// skipBlockSlots bounds the blocks compared at once by all background comparisons; nil is no bound.
var skipBlockSlots = newSkipBlockSlots(os.Getenv("E2B_SKIP_UNCHANGED_MAX_BLOCKS"))

func newSkipBlockSlots(v string) chan struct{} {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return nil
	}

	return make(chan struct{}, n)
}

// skipSlotMaxWait bounds a background comparison's wait for a slot, as its export holds the guest's huge pages.
var skipSlotMaxWait = 2 * time.Second

// skipUrgentSlots bounds the expedited comparisons (MemfdCache.Expedite) to as many as skipBlockSlots.
var skipUrgentSlots = newSkipUrgentSlots(skipBlockSlots)

func newSkipUrgentSlots(global chan struct{}) chan struct{} {
	if global == nil {
		return nil
	}

	return make(chan struct{}, cap(global))
}

func skipSlotsPerExport(global chan struct{}) int {
	return min(max(2, cap(global)/4), 4)
}

// skipSlots are the slots of one background comparison: per block one of its own and one of global, or one of
// urgentPool once urgent is closed.
type skipSlots struct {
	global     chan struct{}
	urgentPool chan struct{}
	mine       chan struct{}
	urgent     <-chan struct{}
	maxWait    time.Duration // skipSlotMaxWait
	short      func() bool   // hugePagesShort
	gaveUp     atomic.Pointer[string]
}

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

func (s *skipSlots) giveUp(reason string) {
	s.gaveUp.CompareAndSwap(nil, &reason)
}

func (s *skipSlots) gaveUpReason() string {
	if s == nil {
		return ""
	}
	if r := s.gaveUp.Load(); r != nil {
		return *r
	}

	return ""
}

// compareBlockBounded runs compare once it has its slots. It returns false without comparing, leaving the block dirty,
// when ctx ends or the export gave up: no global slot within maxWait, or none at once while huge pages are short.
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

// hugePagesShort reports whether under a tenth of the huge page pool is free and unreserved, checked once a second.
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

type guestView interface {
	Slice(offset, size int64) ([]byte, error)
}

// baseReader is read into a buffer, not sliced: ReadAt recovers memory faults and keeps the device open while it
// reads, a slice does neither.
type baseReader interface {
	ReadAt(ctx context.Context, p []byte, off int64) (int, error)
}

// SkipUnchangedBlocks returns the dirty blocks of guest that differ from base, the memory the sandbox was resumed
// from; without write protection a page only read counts as dirty. A block that cannot be read stays dirty.
func SkipUnchangedBlocks(ctx context.Context, guest guestView, base baseReader, dirty *roaring.Bitmap, blockSize int64) *roaring.Bitmap {
	return skipUnchangedBlocks(ctx, guest, base, dirty, blockSize, nil)
}

// SkipUnchangedBlocksInBackground is SkipUnchangedBlocks for a comparison after the pause has returned, bounded by
// the slots it shares with the others (skipSlots); it gives up, leaving the rest dirty, rather than queue long.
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

// SetPanicOnFault is per goroutine, so each worker guards its own reads of the guest mapping.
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
