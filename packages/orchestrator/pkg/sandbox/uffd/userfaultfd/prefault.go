//go:build linux

package userfaultfd

import (
	"context"
	"errors"
	"fmt"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// ErrPrefaultBusy reports a prefault not tried, nothing installed: a writer holds or wants settleRequests. The caller
// waits for it without the slots it holds (WaitSettled), which waiting here would keep from every other sandbox.
var ErrPrefaultBusy = errors.New("prefault deferred: sandbox memory is being settled")

// Prefault proactively copies a page to guest memory at the given offset
// to speed up sandbox starts. EEXIST (already mapped) is handled gracefully;
// a Prefault against an already-closed userfaultfd returns ErrClosed.
//
// installed reports whether THIS call copied the page into the guest. It is
// false on every nil-error path that didn't copy — tracker said the page is
// already resident (skipped), a demand fault won the install race (present),
// or the copy hit EAGAIN and the prefetcher won't retry (deferred) — so
// callers can keep "copied" accounting consistent with the per-page prefault
// metric's result label.
func (u *Userfaultfd) Prefault(ctx context.Context, offset int64, data []byte) (installed bool, e error) {
	// Record install latency / installed bytes / attempt count once per
	// prefault, tagged by outcome. Begun before the RLock so the latency
	// includes lock wait; with the data already in memory the remainder is
	// the UFFDIO_COPY itself, making this a host-contention proxy.
	sw := prefaultTimer.Begin()
	record := true
	result := faultResultInstalled
	var installedBytes int64
	defer func() {
		if record {
			sw.RecordRaw(ctx, installedBytes, prefaultAttrs[u.genBucket][result])
		}
	}()

	// Test hook: fires before settleRequests.RLock so that a test can park
	// the goroutine here, call Close() concurrently, then release and observe
	// that the closed check below returns ErrClosed without calling
	// UFFDIO_COPY.
	if h := u.testFaultHook.Load(); h != nil {
		(*h)(0, faultPhaseBeforePrefaultRLock)
	}

	// Not RLock: a prefault must neither hold off Close nor keep its caller's slots while a writer runs.
	if !u.settleRequests.TryRLock() {
		record = false

		return false, ErrPrefaultBusy
	}
	defer u.settleRequests.RUnlock()

	// Close() sets closed under Lock(). Seeing it here under RLock means the
	// fd is already closed and its number may have been recycled by the OS —
	// skip instead of calling UFFDIO_COPY and getting EBADF/ENOTTY, and
	// report ErrClosed so the caller can stop and keep its own accounting
	// consistent. Not recorded: on sandbox stop the copy workers drain every
	// remaining queued page through this path, which would flood the metric
	// with teardown noise.
	if u.closed {
		record = false

		return false, ErrClosed
	}

	ctx, span := tracer.Start(ctx, "prefault page")
	defer span.End()

	addr, err := u.ma.GetHostVirtAddr(offset)
	if err != nil {
		result = faultResultError

		return false, fmt.Errorf("failed to get host virtual address: %w", err)
	}

	// A prefault installs one copy unit (u.copySize, a whole host page), the
	// same as a demand fault. Prefault bypasses Serve's address alignment,
	// so the caller must pass a copy-unit-aligned offset; otherwise
	// UFFDIO_COPY would place the data at a different address than it was
	// read for.
	if len(data) != int(u.copySize) {
		result = faultResultError

		return false, fmt.Errorf("data length (%d) does not match copy size (%d)", len(data), u.copySize)
	}

	if addr&(u.copySize-1) != 0 {
		result = faultResultError

		return false, fmt.Errorf("prefault address %#x is not aligned to copy size %d", addr, u.copySize)
	}

	idx := uint32(header.BlockIdx(offset, int64(u.pageSize)))
	n := u.blocksPerCopy()
	state := u.pageTracker.Get(idx)
	if state != block.NotPresent {
		// Dirty/Zero: the page is already resident (or zero-installed) — a
		// demand fault got there first, so this prefetch arrived too late.
		// Removed: the guest freed the page (madvise); it must read back as
		// zeros, so installing source content would resurrect stale data.
		result = faultResultSkipped

		return false, nil
	}

	// Prefault as a read so the page gets WP set. A concurrent on-demand
	// fault that installs the page first returns faultAlreadyPresent (EEXIST).
	outcome, err := u.faultPage(
		ctx,
		addr,
		offset,
		block.Read,
		directDataSource{data: data},
		nil,
	)
	if err != nil {
		result = faultResultError
		span.RecordError(err)

		return false, fmt.Errorf("failed to fault page: %w", err)
	}

	switch outcome {
	case faultInstalled, faultAlreadyPresent:
		if outcome == faultInstalled {
			// Page copied by this prefault → count its bytes, and record it
			// Clean: installed WP-armed with content identical to the source,
			// so the snapshot diff can inherit it from the parent layer until
			// a write promotes it to Dirty. MarkInstalled (not SetRange) so a
			// suspended prefault can't downgrade a page a concurrent WP fault
			// already promoted. On a lost install race (EEXIST) the winning
			// demand serve counted the bytes and records the state.
			installed = true
			installedBytes = int64(u.copySize)
			u.pageTracker.MarkInstalled(idx, idx+n, block.Clean)
		} else {
			result = faultResultPresent
		}
		u.addPrefetchRange(offset, block.Prefetch)
	case faultDeferred:
		// The prefetcher does not retry: this page will not be prefaulted.
		result = faultResultDeferred
		span.AddEvent("prefault: write returned EAGAIN")
	case faultDiscarded:
		result = faultResultDiscarded
		span.AddEvent("prefault: discarded (process gone)")
	default:
		result = faultResultError

		return false, fmt.Errorf("unexpected faultOutcome: %#v", outcome)
	}

	return installed, nil
}

// WaitSettled returns once no writer holds or waits for settleRequests, holding nothing afterwards.
func (u *Userfaultfd) WaitSettled() {
	u.settleRequests.RLock()
	u.settleRequests.RUnlock()
}

// directDataSource wraps a single page's bytes; off is ignored because the
// caller hands us exactly the page contents.
type directDataSource struct {
	data []byte
}

// ReadAt recovers a memory fault: d.data is often a view of a cache file mapping.
func (d directDataSource) ReadAt(ctx context.Context, p []byte, _ int64) (n int, err error) {
	err = block.RunFaultSafe(ctx, func() error {
		n = copy(p, d.data)

		return nil
	})

	return n, err
}

// Slice hands the page bytes over as-is, so prefaults skip the scratch copy.
func (d directDataSource) Slice(_ context.Context, _, length int64) ([]byte, error) {
	if int64(len(d.data)) < length {
		return nil, fmt.Errorf("short page data: got %d, want %d", len(d.data), length)
	}

	return d.data[:length], nil
}
