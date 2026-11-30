//go:build linux

package prefetch

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/userfaultfd"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// slotBackend installs every page after a short delay and records how many
// Prefault calls were in progress at once.
type slotBackend struct {
	uffd.MemoryBackend

	delay     time.Duration
	calls     atomic.Int64
	inFlight  atomic.Int64
	maxFlight atomic.Int64
}

func (c *slotBackend) Prefault(context.Context, int64, []byte) (bool, error) {
	n := c.inFlight.Add(1)
	for {
		m := c.maxFlight.Load()
		if n <= m || c.maxFlight.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(c.delay)
	c.inFlight.Add(-1)
	c.calls.Add(1)

	return true, nil
}

func newSlotPrefetcher(t *testing.T, delay time.Duration) (*Prefetcher, *slotBackend) {
	t.Helper()

	log, err := logger.NewDevelopmentLogger()
	require.NoError(t, err)

	b := &slotBackend{delay: delay}

	return &Prefetcher{logger: log, uffd: b}, b
}

// setCopySlots replaces the package's copy slots for one test.
func setCopySlots(t *testing.T, n int) {
	t.Helper()

	old := copySlots
	copySlots = nil
	if n > 0 {
		copySlots = make(chan struct{}, n)
	}
	t.Cleanup(func() { copySlots = old })
}

func TestNewCopySlots(t *testing.T) {
	t.Parallel()

	for _, v := range []string{"", "0", "-3", "x"} {
		require.Nil(t, newCopySlots(v), "E2B_UFFD_PREFETCH_COPIERS=%q", v)
	}
	require.Equal(t, 8, cap(newCopySlots("8")))
}

// With E2B_UFFD_PREFETCH_COPIERS=2, six copy workers sharing a queue never
// have more than two pages in flight, copy every page, and give every slot
// back.
//
//nolint:paralleltest // replaces the package's copySlots
func TestCopyWorkersHonourCopySlots(t *testing.T) {
	setCopySlots(t, 2)
	p, b := newSlotPrefetcher(t, 2*time.Millisecond)

	ctx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	const pages = 30
	copyCh := make(chan prefetchData, pages)
	for range pages {
		copyCh <- prefetchData{}
	}
	close(copyCh)

	var copied, skipped atomic.Uint64
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() { p.copyWorker(ctx, cancelRun, copyCh, &copied, &skipped) })
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	waitDone(t, done)

	require.EqualValues(t, pages, copied.Load())
	require.EqualValues(t, pages, b.calls.Load())
	require.LessOrEqual(t, b.maxFlight.Load(), int64(2))
	require.Empty(t, copySlots, "every slot must be given back")
}

// With copy slots a batch stops after slotBatchPages pages and leaves the
// rest queued for the next batch; without them it copies the whole queue.
//
//nolint:paralleltest // replaces the package's copySlots
func TestCopyQueuedBatchBound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		slots  int
		copied uint64
		left   int
	}{
		{name: "slots", slots: 1, copied: slotBatchPages, left: 20 - slotBatchPages},
		{name: "no slots", slots: 0, copied: 20, left: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCopySlots(t, tc.slots)
			p, _ := newSlotPrefetcher(t, 0)

			ctx, cancelRun := context.WithCancel(t.Context())
			defer cancelRun()

			copyCh := make(chan prefetchData, 19)
			for range 19 {
				copyCh <- prefetchData{}
			}

			var copied, skipped atomic.Uint64
			stop, busy := p.copyQueued(ctx, cancelRun, prefetchData{}, copyCh, &copied, &skipped)

			require.False(t, stop)
			require.Nil(t, busy)
			require.Equal(t, tc.copied, copied.Load())
			require.Len(t, copyCh, tc.left)
		})
	}
}

// A page queued for longer than a view stays safe to read is not installed
// from its view but left to the guest's fault; a fresh one is installed.
//
//nolint:paralleltest // replaces the package's copySlots
func TestCopyQueuedSkipsAStaleView(t *testing.T) {
	setCopySlots(t, 0)
	p, b := newSlotPrefetcher(t, 0)

	ctx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	copyCh := make(chan prefetchData, 1)
	copyCh <- prefetchData{offset: 4096, fetchedAt: time.Now()}
	stale := prefetchData{offset: 0, fetchedAt: time.Now().Add(-2 * block.ViewMaxAge())}

	var copied, skipped atomic.Uint64
	stop, busy := p.copyQueued(ctx, cancelRun, stale, copyCh, &copied, &skipped)
	require.False(t, stop)
	require.Nil(t, busy)
	require.EqualValues(t, 1, b.calls.Load(), "only the fresh page is installed")
	require.EqualValues(t, 1, copied.Load())
	require.EqualValues(t, 1, skipped.Load())
}

// busyBackend reports the sandbox busy for the first prefault and records how
// many copy slots were taken while the worker waited for it.
type busyBackend struct {
	uffd.MemoryBackend

	calls       atomic.Int64
	waits       atomic.Int64
	slotsInWait atomic.Int64
}

func (b *busyBackend) Prefault(context.Context, int64, []byte) (bool, error) {
	if b.calls.Add(1) == 1 {
		return false, userfaultfd.ErrPrefaultBusy
	}

	return true, nil
}

func (b *busyBackend) WaitSettled(context.Context) {
	b.waits.Add(1)
	b.slotsInWait.Store(int64(len(copySlots)))
}

// A batch that meets a sandbox being settled waits for it without its copy
// slot, then copies the page it had not copied.
//
//nolint:paralleltest // replaces the package's copySlots
func TestCopyBatchWaitsForABusySandboxWithoutItsSlot(t *testing.T) {
	setCopySlots(t, 1)
	log, err := logger.NewDevelopmentLogger()
	require.NoError(t, err)
	b := &busyBackend{}
	p := &Prefetcher{logger: log, uffd: b}

	ctx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	var copied, skipped atomic.Uint64
	stop := p.copyBatch(ctx, cancelRun, prefetchData{offset: 7}, make(chan prefetchData), &copied, &skipped)

	require.False(t, stop)
	require.EqualValues(t, 2, b.calls.Load(), "the page is tried again")
	require.EqualValues(t, 1, b.waits.Load())
	require.Zero(t, b.slotsInWait.Load(), "the wait holds no copy slot")
	require.EqualValues(t, 1, copied.Load())
	require.Zero(t, skipped.Load())
	require.Empty(t, copySlots, "every slot must be given back")
}
