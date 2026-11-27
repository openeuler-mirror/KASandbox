//go:build linux

package prefetch

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/userfaultfd"
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
)

// copySlots, set by E2B_UFFD_PREFETCH_COPIERS=K with K > 0, lets at most K
// prefetch copy batches run at once in the process. A demand-fault worker
// runs only once a P picks it up, and with many resumes in flight the copy
// workers (8 per sandbox by default) otherwise keep every P busy from one
// UFFDIO_COPY to the next. A worker takes a slot before it pins its thread
// and waits for one parked, so a waiting worker holds no P and no thread.
// Nil when the switch is off: no bound, as before.
var copySlots = newCopySlots(os.Getenv("E2B_UFFD_PREFETCH_COPIERS"))

// slotBatchPages bounds a batch while copySlots is set, so that the slots
// pass between the resumes in flight instead of staying with whichever
// sandbox has the longest queue.
const slotBatchPages = 16

func newCopySlots(v string) chan struct{} {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return nil
	}

	return make(chan struct{}, n)
}

// acquireCopySlot waits for a copy slot when they are bounded. It is false
// only if ctx ends first.
func acquireCopySlot(ctx context.Context) bool {
	if copySlots == nil {
		return true
	}

	select {
	case copySlots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func releaseCopySlot() {
	if copySlots != nil {
		<-copySlots
	}
}

// copyQueued copies d, then every page already waiting in copyCh, without
// blocking; with copy slots, at most slotBatchPages pages, leaving the rest
// queued. It reports whether the worker is done: the run is over, the channel
// is closed, or the uffd is gone.
func (p *Prefetcher) copyQueued(
	ctx context.Context,
	cancelRun context.CancelFunc,
	d prefetchData,
	copyCh <-chan prefetchData,
	copiedCount *atomic.Uint64,
	skippedCount *atomic.Uint64,
) bool {
	for n := 1; ; n++ {
		installed, err := p.prefault(ctx, d)
		switch {
		case errors.Is(err, userfaultfd.ErrClosed):
			// The uffd is gone (sandbox teardown): every remaining queued
			// page would hit the same path. Cancel the run so the fetch
			// workers stop pulling pages nobody will copy, and count
			// nothing, keeping stage="copied" consistent with the
			// per-page prefault metric, which skips this path too.
			cancelRun()

			return true
		case err != nil:
			p.logger.Debug(ctx, "prefetch: failed to copy page",
				zap.Int64("offset", d.offset),
				zap.Error(err),
			)
			skippedCount.Add(1)
		case installed:
			copiedCount.Add(1)
		default:
			// A nil error doesn't mean this prefault copied the page: it may
			// have been skipped (already resident), lost the install race to
			// a demand fault, or deferred on EAGAIN. Count those as skipped so
			// stage="copied" matches prefault{result="installed"} exactly.
			skippedCount.Add(1)
		}

		if ctx.Err() != nil {
			return true
		}
		if copySlots != nil && n >= slotBatchPages {
			return false
		}
		select {
		case next, ok := <-copyCh:
			if !ok {
				return true
			}
			d = next
		default:
			return false
		}
	}
}

// prefault installs one page.
func (p *Prefetcher) prefault(ctx context.Context, d prefetchData) (bool, error) {
	return p.uffd.Prefault(ctx, d.offset, d.data)
}

// copyBatch copies the page and those already queued behind it in one go into
// pages taken from the sandbox's home node, by a thread on that node while
// other nodes are busy too; the thread is let go before the worker waits on the
// channel again. With E2B_UFFD_PREFETCH_COPIERS the batch waits for a slot
// first, before the thread is pinned. It reports whether the worker stops.
func (p *Prefetcher) copyBatch(ctx context.Context, cancelRun context.CancelFunc, d prefetchData, copyCh <-chan prefetchData, copied, skipped *atomic.Uint64) bool {
	if !acquireCopySlot(ctx) {
		return true
	}
	defer releaseCopySlot()
	defer numaspread.Prefer(ctx)()
	defer numaspread.Pin(ctx)()

	return p.copyQueued(ctx, cancelRun, d, copyCh, copied, skipped)
}
