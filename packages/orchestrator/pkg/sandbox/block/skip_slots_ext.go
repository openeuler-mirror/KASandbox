package block

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// skipSlotMaxWait is how long a background comparison waits for a slot of
// skipBlockSlots before it gives up comparing: the blocks it has not compared
// yet stay dirty and are copied. The export holds the sandbox's guest memory
// in the huge page pool until it ends, and a node whose pool is full refuses
// new resumes, so a comparison queued behind other exports must not keep it.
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
