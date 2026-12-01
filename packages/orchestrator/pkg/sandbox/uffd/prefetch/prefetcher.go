//go:build linux

package prefetch

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/userfaultfd"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/template/metadata"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/units"
)

var tracer = otel.Tracer("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/uffd/prefetch")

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

type prefetchData struct {
	offset int64
	data   []byte
	// fetchedAt is when data was taken from the source; see stale.
	fetchedAt time.Time
}

// extent is a run of contiguous block indices fetched from the source in a
// single source.Slice call. Coalescing contiguous indices into one extent
// turns many small sequential reads into fewer, larger ones. The copy phase
// always stays per-block (split out of the fetched extent) because
// Userfaultfd.Prefault installs one page per call (UFFDIO_COPY itself accepts
// a page-multiple length, so batching the copy is possible but not done here).
type extent struct {
	startIdx uint64
	blocks   int
}

// coalesceIndices groups sorted, deduplicated block indices into maximal
// contiguous runs, each capped at maxBlocks. With maxBlocks<=1 every extent is
// a single block, reproducing the per-block fetch exactly (coalescing off).
func coalesceIndices(indices []uint64, maxBlocks int) []extent {
	if maxBlocks < 1 {
		maxBlocks = 1
	}

	out := make([]extent, 0, len(indices))
	for i := 0; i < len(indices); {
		n := 1
		for i+n < len(indices) && indices[i+n] == indices[i+n-1]+1 && n < maxBlocks {
			n++
		}

		out = append(out, extent{startIdx: indices[i], blocks: n})
		i += n
	}

	return out
}

// Prefetcher handles background prefetching of memory pages.
// It proactively fetches pages that are known to be needed based on the prefetch mapping
// collected during template build.
//
// The prefetcher works in two parallel phases:
// 1. Fetch phase: Immediately starts fetching pages from the source (populates cache)
// 2. Copy phase: Once uffd is ready, copies the fetched pages to guest memory
//
// Both phases run with their own parallelism limits and don't block each other.
type Prefetcher struct {
	logger  logger.Logger
	source  block.Slicer
	uffd    uffd.MemoryBackend
	mapping *metadata.MemoryPrefetchMapping
	// Prefault installs each fetched page into the guest via UFFDIO_COPY (the
	// copy phase). New defaults it to true. Set it false for a "fetch-only"
	// run: the prefetcher only warms the shared chunk cache and the guest still
	// faults (served fast from the warm cache). Fetch-only is used for the
	// last-cycle diff, whose multi-GiB prefault would load UFFDIO_COPY onto the
	// resume-critical path for no workload gain and would regress warm resumes.
	Prefault     bool
	featureFlags *featureflags.Client
}

func New(
	logger logger.Logger,
	source block.Slicer,
	uffd uffd.MemoryBackend,
	mapping *metadata.MemoryPrefetchMapping,
	featureFlags *featureflags.Client,
) *Prefetcher {
	return &Prefetcher{
		logger:       logger,
		source:       source,
		uffd:         uffd,
		mapping:      mapping,
		Prefault:     true,
		featureFlags: featureFlags,
	}
}

// Start begins the background prefetching process.
// This is fire-and-forget - errors are logged but don't affect sandbox operation.
// The prefetcher will stop when the context is cancelled.
//
// The prefetcher starts fetching pages from the source immediately (to populate the cache),
// while simultaneously waiting for the uffd handler. Once the handler is ready, it starts
// copying the fetched pages to guest memory.
func (p *Prefetcher) Start(ctx context.Context) error {
	ctx = storage.WithSkipCacheWriteback(ctx)

	ctx, span := tracer.Start(ctx, "start prefetch")
	defer span.End()

	if p.mapping == nil {
		p.logger.Debug(ctx, "prefetch: no mapping provided, skipping")

		return nil
	}

	indices := p.mapping.Indices
	if len(indices) == 0 {
		p.logger.Debug(ctx, "prefetch: no pages to prefetch")

		return nil
	}

	// Get worker counts and coalescing config from feature flags at runtime
	maxFetchWorkers := p.featureFlags.IntFlag(ctx, featureflags.MemoryPrefetchMaxFetchWorkers)
	maxCopyWorkers := p.featureFlags.IntFlag(ctx, featureflags.MemoryPrefetchMaxCopyWorkers)
	coalesceMaxMB := p.featureFlags.IntFlag(ctx, featureflags.MemoryPrefetchCoalesceMaxMB)

	// cancelRun aborts the whole run early. Copy workers fire it on ErrClosed
	// (uffd gone: sandbox teardown) so fetch workers stop fetching and
	// queueing pages nobody will ever copy, instead of running the fetch
	// phase to completion for a dead sandbox.
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	blockSize := p.mapping.BlockSize
	totalPages := len(indices)

	// Record the recorded working-set size for this run, tagged by mode so the
	// fetch-only (last-cycle) distribution is separable from the prefaulted
	// init trace. Available for rollout dashboards without Tempo sampling.
	modeAttr := modeFetchAttr
	if p.Prefault {
		modeAttr = modePrefaultAttr
	}
	mappingBlocksHistogram.Record(ctx, int64(totalPages), modeAttr)

	span.SetAttributes(
		attribute.Int64("prefetch.total_pages", int64(totalPages)),
		attribute.Int64("prefetch.block_size", blockSize),
		attribute.Int("prefetch.max_fetch_workers", maxFetchWorkers),
		attribute.Int("prefetch.max_copy_workers", maxCopyWorkers),
		attribute.Int("prefetch.coalesce_max_mb", coalesceMaxMB),
		attribute.Bool("prefetch.prefault", p.Prefault),
	)

	p.logger.Debug(ctx, "prefetch: starting background prefetch",
		zap.Int("total_pages", totalPages),
		zap.Int64("block_size", blockSize),
		zap.Int("max_fetch_workers", maxFetchWorkers),
		zap.Int("max_copy_workers", maxCopyWorkers),
		zap.Int("coalesce_max_mb", coalesceMaxMB),
	)

	// Coalesce contiguous blocks into extents. maxBlk<=1 (coalesceMaxMB<=0,
	// the default) reproduces the per-block fetch exactly.
	maxBlk := 1
	if coalesceMaxMB > 0 && blockSize > 0 {
		maxBlk = max(1, int(units.MBToBytes(int64(coalesceMaxMB))/blockSize))
	}
	extents := coalesceIndices(indices, maxBlk)
	span.SetAttributes(attribute.Int("prefetch.extents", len(extents)))

	// Channels for work distribution
	// Fetch channel: all extents to fetch (large buffer so main goroutine doesn't block)
	fetchCh := make(chan extent, len(extents))
	// Copy channel: pages fetched successfully, ready to install. Only created
	// when prefaulting; a fetch-only run leaves it nil and skips the copy phase,
	// so fetched bytes are dropped after warming the cache (no in-memory pile-up).
	var copyCh chan prefetchData
	if p.Prefault {
		copyCh = make(chan prefetchData, totalPages)
	}

	// Counters for statistics
	var fetchedCount atomic.Uint64
	var copiedCount atomic.Uint64
	var fetchSkippedCount atomic.Uint64
	var copySkippedCount atomic.Uint64

	var fetchWg sync.WaitGroup
	var copyWg sync.WaitGroup

	runStart := time.Now()
	// Set by the copy coordinator once uffd is ready; stays nil if the
	// context is cancelled before the copy phase ever starts. Holds a
	// *time.Time (not UnixNano) so the monotonic reading survives and the
	// duration below is immune to wall-clock steps.
	var copyStart atomic.Pointer[time.Time]

	// Queue all extents to fetch, in offset order.
	for _, e := range extents {
		fetchCh <- e
	}
	close(fetchCh)

	// Start fetch workers - they populate the cache and queue offsets for copy
	for range maxFetchWorkers {
		fetchWg.Go(func() {
			p.fetchWorker(ctx, fetchCh, copyCh, blockSize, &fetchedCount, &fetchSkippedCount)
		})
	}

	// Start copy coordinator - waits for uffd ready, then spawns copy workers.
	// Skipped entirely for fetch-only runs.
	if p.Prefault {
		copyWg.Go(func() {
			p.startCopyWorkers(ctx, cancelRun, copyCh, maxCopyWorkers, &copyStart, &copiedCount, &copySkippedCount)
		})
	}

	// Wait for fetch workers to complete
	fetchWg.Wait()
	fetchDuration := time.Since(runStart)
	// Close copy channel when all fetch workers are done
	if copyCh != nil {
		close(copyCh)
	}

	// Wait for copy workers to complete
	copyWg.Wait()

	// Export the run stats: per-stage page counts plus phase durations. The
	// fetch and copy phases overlap; "total" spans the whole run.
	pagesCounter.Add(ctx, int64(fetchedCount.Load()), stageFetchedAttr)
	pagesCounter.Add(ctx, int64(fetchSkippedCount.Load()), stageFetchSkippedAttr)
	pagesCounter.Add(ctx, int64(copiedCount.Load()), stageCopiedAttr)
	pagesCounter.Add(ctx, int64(copySkippedCount.Load()), stageCopySkippedAttr)
	durationHistogram.Record(ctx, fetchDuration.Milliseconds(), phaseFetchAttr)
	if cs := copyStart.Load(); cs != nil {
		durationHistogram.Record(ctx, time.Since(*cs).Milliseconds(), phaseCopyAttr)
	}
	durationHistogram.Record(ctx, time.Since(runStart).Milliseconds(), phaseTotalAttr)

	p.logger.Debug(ctx, "prefetch: completed",
		zap.Uint64("fetched", fetchedCount.Load()),
		zap.Uint64("copied", copiedCount.Load()),
		zap.Uint64("fetch_skipped", fetchSkippedCount.Load()),
		zap.Uint64("copy_skipped", copySkippedCount.Load()),
		zap.Int("total", totalPages),
	)

	return nil
}

// startCopyWorkers waits for uffd to be ready, then starts copy workers
func (p *Prefetcher) startCopyWorkers(
	ctx context.Context,
	cancelRun context.CancelFunc,
	copyCh chan prefetchData,
	maxCopyWorkers int,
	copyStart *atomic.Pointer[time.Time],
	copiedCount *atomic.Uint64,
	copySkippedCount *atomic.Uint64,
) {
	// Wait for uffd to be ready
	select {
	case <-ctx.Done():
		return
	case <-p.uffd.Ready():
	}

	now := time.Now()
	copyStart.Store(&now)

	p.logger.Debug(ctx, "prefetch: uffd ready, starting copy workers")

	// Start copy workers
	var copyWorkerWg sync.WaitGroup

	for range maxCopyWorkers {
		copyWorkerWg.Go(func() {
			p.copyWorker(ctx, cancelRun, copyCh, copiedCount, copySkippedCount)
		})
	}

	copyWorkerWg.Wait()
}

// fetchWorker fetches extents from the source to populate the cache. An
// extent is one contiguous run of blocks fetched in a single source.Slice
// call; with coalescing off (the default) every extent is a single block,
// reproducing the plain per-block fetch. The copy phase always stays
// per-block: an extent is split into page-sized sub-slices because
// Userfaultfd.Prefault installs one page per call.
func (p *Prefetcher) fetchWorker(
	ctx context.Context,
	fetchCh <-chan extent,
	copyCh chan<- prefetchData,
	blockSize int64,
	fetchedCount *atomic.Uint64,
	skippedCount *atomic.Uint64,
) {
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-fetchCh:
			if !ok {
				return
			}

			baseOffset := header.BlockOffset(int64(e.startIdx), blockSize)

			// Fetch from source - this populates the cache. A multi-block
			// extent is one larger sequential read spanning e.blocks pages.
			fetchedAt := time.Now()
			data, err := p.source.Slice(ctx, baseOffset, blockSize*int64(e.blocks))
			if err != nil {
				p.logger.Debug(ctx, "prefetch: failed to fetch extent",
					zap.Int64("offset", baseOffset),
					zap.Int("blocks", e.blocks),
					zap.Error(err),
				)
				skippedCount.Add(uint64(e.blocks))

				continue
			}

			// Guard against a short read with a nil error: the per-page slicing
			// below indexes up to blockSize*e.blocks and would panic (slice
			// bounds out of range) — which crashes the whole orchestrator — if
			// the source returned fewer bytes than requested.
			if int64(len(data)) < blockSize*int64(e.blocks) {
				p.logger.Debug(ctx, "prefetch: short read from source",
					zap.Int64("offset", baseOffset),
					zap.Int("blocks", e.blocks),
					zap.Int("got_bytes", len(data)),
				)
				skippedCount.Add(uint64(e.blocks))

				continue
			}

			fetchedCount.Add(uint64(e.blocks))

			// Queue each page for copy (non-blocking - channel has enough
			// capacity). Fetch-only runs pass a nil copyCh: warming the cache is
			// the whole job, so the fetched bytes are dropped here.
			if copyCh == nil {
				continue
			}
			for b := range e.blocks {
				off := baseOffset + int64(b)*blockSize
				sub := data[int64(b)*blockSize : int64(b+1)*blockSize]
				select {
				case copyCh <- prefetchData{offset: off, data: sub, fetchedAt: fetchedAt}:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// copyWorker copies pages to guest memory via uffd
func (p *Prefetcher) copyWorker(
	ctx context.Context,
	cancelRun context.CancelFunc,
	copyCh <-chan prefetchData,
	copiedCount *atomic.Uint64,
	skippedCount *atomic.Uint64,
) {
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-copyCh:
			if !ok {
				return
			}

			if p.copyBatch(ctx, cancelRun, d, copyCh, copiedCount, skippedCount) {
				return
			}
		}
	}
}

// settleWaiter is the part of uffd.Uffd that lets a copy worker wait, without
// its slot, for a sandbox whose memory is being settled.
type settleWaiter interface {
	WaitSettled(ctx context.Context)
}

// copyBatch copies the page and those already queued behind it in one go into
// pages taken from the sandbox's home node, by a thread on that node while
// other nodes are busy too; the thread is let go before the worker waits on the
// channel again. With E2B_UFFD_PREFETCH_COPIERS the batch waits for a slot
// first, before the thread is pinned. A batch that meets a sandbox whose memory
// is being settled gives its slot back and its thread up, waits for that
// sandbox without them and goes on from the page it did not copy. It reports
// whether the worker stops.
func (p *Prefetcher) copyBatch(ctx context.Context, cancelRun context.CancelFunc, d prefetchData, copyCh <-chan prefetchData, copied, skipped *atomic.Uint64) bool {
	for {
		if !acquireCopySlot(ctx) {
			return true
		}
		done, busy := p.copySlotBatch(ctx, cancelRun, d, copyCh, copied, skipped)
		if busy == nil {
			return done
		}
		d = *busy
		if w, ok := p.uffd.(settleWaiter); ok {
			w.WaitSettled(ctx)
		}
		if ctx.Err() != nil {
			return true
		}
	}
}

// copySlotBatch runs one batch with the copy slot taken, on a thread of the
// sandbox's home node, and gives both back. With copy slots a prefault does
// not wait for a busy sandbox while it holds one (userfaultfd.WithNodeSlot).
func (p *Prefetcher) copySlotBatch(ctx context.Context, cancelRun context.CancelFunc, d prefetchData, copyCh <-chan prefetchData, copied, skipped *atomic.Uint64) (bool, *prefetchData) {
	defer releaseCopySlot()
	defer numaspread.Prefer(ctx)()
	defer numaspread.Pin(ctx)()
	if copySlots != nil {
		ctx = userfaultfd.WithNodeSlot(ctx)
	}

	return p.copyQueued(ctx, cancelRun, d, copyCh, copied, skipped)
}

// copyQueued copies d, then every page already waiting in copyCh, without
// blocking; with copy slots, at most slotBatchPages pages, leaving the rest
// queued. It reports whether the worker is done: the run is over, the channel
// is closed, or the uffd is gone; and the page it did not try because the
// sandbox's memory is being settled (userfaultfd.ErrPrefaultBusy), if any.
func (p *Prefetcher) copyQueued(
	ctx context.Context,
	cancelRun context.CancelFunc,
	d prefetchData,
	copyCh <-chan prefetchData,
	copiedCount *atomic.Uint64,
	skippedCount *atomic.Uint64,
) (bool, *prefetchData) {
	for n := 1; ; n++ {
		installed, err := p.prefault(ctx, d)
		switch {
		case errors.Is(err, userfaultfd.ErrPrefaultBusy):
			return false, &d
		case errors.Is(err, userfaultfd.ErrClosed):
			// The uffd is gone (sandbox teardown): every remaining queued
			// page would hit the same path. Cancel the run so the fetch
			// workers stop pulling pages nobody will copy, and count
			// nothing, keeping stage="copied" consistent with the
			// per-page prefault metric, which skips this path too.
			cancelRun()

			return true, nil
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
			return true, nil
		}
		if copySlots != nil && n >= slotBatchPages {
			return false, nil
		}
		select {
		case next, ok := <-copyCh:
			if !ok {
				return true, nil
			}
			d = next
		default:
			return false, nil
		}
	}
}

// prefault installs one page, unless it waited in the queue too long (stale).
func (p *Prefetcher) prefault(ctx context.Context, d prefetchData) (bool, error) {
	if d.stale() {
		return false, nil
	}

	return p.uffd.Prefault(ctx, d.offset, d.data)
}

// stale reports a page queued for longer than a view of a block cache stays
// safe to read (block.ViewMaxAge). Its data is often such a view, and a cache
// closed meanwhile (the disk-pressure eviction) keeps the view's addresses
// reserved only for a while; after that another mapping may take them and the
// install would copy it into the guest. A stale page is not installed but
// counted as skipped: the guest's fault on it is served from the source then.
func (d prefetchData) stale() bool {
	return !d.fetchedAt.IsZero() && time.Since(d.fetchedAt) > block.ViewMaxAge()
}
