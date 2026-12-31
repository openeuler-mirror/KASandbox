//go:build linux

package prefetch

import (
	"context"
	"errors"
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

// copySlots bounds the prefetch copy batches running at once in the process; nil means no bound.
var copySlots = block.EnvSlots("E2B_UFFD_PREFETCH_COPIERS", 48)

// slotBatchPages bounds a batch under copySlots, so the slots pass between resumes, not stay with the longest queue.
const slotBatchPages = 16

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
// stays per host page (split out of the fetched extent; one block unless the
// block is smaller than the host page) because Userfaultfd.Prefault installs
// one host page per call (UFFDIO_COPY itself accepts a page-multiple length,
// so batching the copy is possible but not done here).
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

// copyUnitBlocks is the number of blocks Userfaultfd.Prefault installs per
// call: one host page. It is 1 unless the block size is smaller than the host
// page (4 KiB memfile blocks on a 64 KiB host).
func copyUnitBlocks(blockSize int64) int {
	if blockSize <= 0 || blockSize >= int64(block.PAGE_SIZE) {
		return 1
	}

	return int(int64(block.PAGE_SIZE) / blockSize)
}

// expandToUnits widens block indices to whole copy units of unitBlocks
// blocks: every unit that contains a recorded index is listed in full, once,
// at the position of its first recorded index. The template prefetch mapping
// is in first-access order, not offset order, so units are deduplicated with
// a set rather than against the previous one. The guest needs the whole host
// page anyway, and a prefault can only install whole host pages. With
// unitBlocks<=1 it returns indices unchanged.
func expandToUnits(indices []uint64, unitBlocks int) []uint64 {
	if unitBlocks <= 1 {
		return indices
	}

	n := uint64(unitBlocks)
	seen := make(map[uint64]struct{}, len(indices))
	out := make([]uint64, 0, len(indices))
	for _, idx := range indices {
		start := idx - idx%n
		if _, ok := seen[start]; ok {
			continue
		}
		seen[start] = struct{}{}
		for b := range n {
			out = append(out, start+b)
		}
	}

	return out
}

// planExtents widens the recorded indices to whole copy units (see
// expandToUnits) and coalesces them into extents of at most maxBlk blocks,
// rounded up to a whole number of units so a capped extent still ends on a
// host-page boundary. A prefault installs a whole host page, so the copy
// phase can then hand each unit over in one piece. With unitBlocks==1 (block
// size >= host page) this is coalesceIndices(indices, maxBlk).
func planExtents(indices []uint64, maxBlk, unitBlocks int) ([]uint64, []extent) {
	unitBlocks = max(unitBlocks, 1)
	indices = expandToUnits(indices, unitBlocks)
	maxBlk = (max(maxBlk, 1) + unitBlocks - 1) / unitBlocks * unitBlocks

	return indices, coalesceIndices(indices, maxBlk)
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
	unitBlocks := copyUnitBlocks(blockSize)
	indices, extents := planExtents(indices, maxBlk, unitBlocks)
	span.SetAttributes(
		attribute.Int("prefetch.extents", len(extents)),
		attribute.Int("prefetch.unit_blocks", unitBlocks),
	)

	baseline := p.sharedBaseline()
	span.SetAttributes(attribute.Bool("prefetch.shared_baseline", baseline != nil))

	// Channels for work distribution
	// Fetch channel: all extents to fetch (large buffer so main goroutine doesn't block)
	fetchCh := make(chan extent, len(extents))
	// Copy channel: pages fetched successfully, ready to install. Only created
	// when prefaulting; a fetch-only run leaves it nil and skips the copy phase,
	// so fetched bytes are dropped after warming the cache (no in-memory pile-up).
	var copyCh chan prefetchData
	if p.Prefault && baseline == nil {
		copyCh = make(chan prefetchData, len(indices)/unitBlocks)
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
			p.fetchWorker(ctx, fetchCh, copyCh, blockSize, unitBlocks, baseline, &fetchedCount, &fetchSkippedCount)
		})
	}

	// Start copy coordinator - waits for uffd ready, then spawns copy workers.
	// Skipped entirely for fetch-only runs.
	if p.Prefault && baseline == nil {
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
// per-unit: an extent is split into sub-slices of unitBlocks blocks (one host
// page, normally one block) because Userfaultfd.Prefault installs one host
// page per call. Extents are a whole number of units (see Start). With a
// shared baseline the extent is published whole, read from the source by the
// baseline itself.
func (p *Prefetcher) fetchWorker(
	ctx context.Context,
	fetchCh <-chan extent,
	copyCh chan<- prefetchData,
	blockSize int64,
	unitBlocks int,
	baseline uffd.SharedBaseline,
	fetchedCount *atomic.Uint64,
	skippedCount *atomic.Uint64,
) {
	unitSize := blockSize * int64(unitBlocks)

	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-fetchCh:
			if !ok {
				return
			}

			baseOffset := header.BlockOffset(int64(e.startIdx), blockSize)

			if baseline != nil {
				if err := baseline.Prefetch(ctx, baseOffset, blockSize*int64(e.blocks)); err != nil {
					p.logger.Debug(ctx, "prefetch: failed to publish extent to shared baseline",
						zap.Int64("offset", baseOffset),
						zap.Int("blocks", e.blocks),
						zap.Error(err),
					)
					skippedCount.Add(uint64(e.blocks))

					continue
				}

				fetchedCount.Add(uint64(e.blocks))

				continue
			}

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

			// Queue each copy unit for copy (non-blocking - channel has enough
			// capacity). Fetch-only runs pass a nil copyCh: warming the cache is
			// the whole job, so the fetched bytes are dropped here.
			if copyCh == nil {
				continue
			}
			for u := range e.blocks / unitBlocks {
				off := baseOffset + int64(u)*unitSize
				sub := data[int64(u)*unitSize : int64(u+1)*unitSize]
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

			// Slot before pin; a batch meeting a settle gives both back, waits and resumes at that page.
			for busy := &d; busy != nil; {
				if !acquireCopySlot(ctx) {
					return
				}
				var done bool
				done, busy = p.copyQueued(ctx, cancelRun, *busy, copyCh, copiedCount, skippedCount)
				releaseCopySlot()
				if done {
					return
				}
				if busy != nil {
					if w, ok := p.uffd.(settleWaiter); ok {
						w.WaitSettled(ctx)
					}
					if ctx.Err() != nil {
						return
					}
				}
			}
		}
	}
}

// settleWaiter lets a copy worker wait, without its slot, for a sandbox whose memory is being settled.
type settleWaiter interface {
	WaitSettled(ctx context.Context)
}

// sharedBaseline returns the backend's shared baseline, or nil when this
// resume has none. A *Uffd always implements SharedBaseline, so the type
// assertion alone would misroute every non-baseline resume into the
// publish-only path (no prefault, no cache warming).
func (p *Prefetcher) sharedBaseline() uffd.SharedBaseline {
	baseline, ok := p.uffd.(uffd.SharedBaseline)
	if !ok || !baseline.HasBaseline() {
		return nil
	}
	return baseline
}

// copyQueued copies d, then the already queued pages (at most slotBatchPages under copySlots), on the home node. It
// returns whether the worker is done, and the page left untried because its sandbox is being settled.
func (p *Prefetcher) copyQueued(
	ctx context.Context,
	cancelRun context.CancelFunc,
	d prefetchData,
	copyCh <-chan prefetchData,
	copiedCount *atomic.Uint64,
	skippedCount *atomic.Uint64,
) (bool, *prefetchData) {
	defer numaspread.Prefer(ctx)()
	defer numaspread.Pin(ctx)()
	for n := 1; ; n++ {
		var installed bool
		var err error
		if !d.stale() {
			installed, err = p.uffd.Prefault(ctx, d.offset, d.data)
		}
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

// stale reports a page queued longer than ViewMaxAge, after which its cache view's addresses may hold another mapping.
func (d prefetchData) stale() bool {
	return !d.fetchedAt.IsZero() && time.Since(d.fetchedAt) > block.ViewMaxAge()
}
