//go:build linux

package block

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// Memfd wraps a memfd received from Firecracker. NewFromFd takes ownership of
// the fd and mmaps it; Close releases both.
type Memfd struct {
	fd   int
	mmap []byte
}

func NewFromFd(fd int) (*Memfd, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)

		return nil, fmt.Errorf("fstat memfd: %w", err)
	}
	// MAP_NORESERVE: a huge page memfd would otherwise reserve the whole guest memory up front.
	b, err := unix.Mmap(fd, 0, int(st.Size), unix.PROT_READ, unix.MAP_SHARED|unix.MAP_NORESERVE)
	if err != nil {
		_ = unix.Close(fd)

		return nil, fmt.Errorf("mmap memfd: %w", err)
	}

	return &Memfd{fd: fd, mmap: b}, nil
}

// Slice returns a zero-copy view of [offset, offset+size). Valid until Close.
func (m *Memfd) Slice(offset, size int64) ([]byte, error) {
	if offset < 0 || offset+size > int64(len(m.mmap)) {
		return nil, fmt.Errorf("range [%d, %d) out of bounds (size %d)", offset, offset+size, len(m.mmap))
	}

	return m.mmap[offset : offset+size], nil
}

// ReadAt implements io.ReaderAt over the mmap view (copying, unlike Slice).
func (m *Memfd) ReadAt(p []byte, off int64) (int, error) {
	b, err := m.Slice(off, int64(len(p)))
	if err != nil {
		return 0, err
	}

	return copy(p, b), nil
}

// Close releases the mmap and the fd. Single-use: every Memfd has exactly
// one owner (NewCacheFromMemfd consumes it during construction; the UFFD
// handshake transfers ownership via atomic Swap), so we don't guard against
// double-close.
func (m *Memfd) Close() error {
	var err error
	if e := unix.Munmap(m.mmap); e != nil {
		err = fmt.Errorf("munmap memfd: %w", e)
	}
	if e := unix.Close(m.fd); e != nil {
		err = errors.Join(err, fmt.Errorf("close memfd: %w", e))
	}

	return err
}

// NewCacheFromMemfd builds a Cache populated from a memfd. The memfd is
// consumed and closed during construction.
func NewCacheFromMemfd(
	ctx context.Context,
	blockSize int64,
	filePath string,
	memfd *Memfd,
	dirty *roaring.Bitmap,
) (*Cache, error) {
	return newCacheFromMemfd(ctx, blockSize, filePath, memfd, dirty, true)
}

// NewCacheFromMemfdKeepOpen builds a Cache populated from a memfd WITHOUT closing
// it, so a sandbox that resumes in place keeps its memory backing. The caller
// (the running VM's memory handler) retains ownership of memfd.
func NewCacheFromMemfdKeepOpen(
	ctx context.Context,
	blockSize int64,
	filePath string,
	memfd *Memfd,
	dirty *roaring.Bitmap,
) (*Cache, error) {
	return newCacheFromMemfd(ctx, blockSize, filePath, memfd, dirty, false)
}

func newCacheFromMemfd(
	ctx context.Context,
	blockSize int64,
	filePath string,
	memfd *Memfd,
	dirty *roaring.Bitmap,
	closeMemfd bool,
) (*Cache, error) {
	ctx, span := tracer.Start(ctx, "export-memory-from-memfd",
		trace.WithAttributes(
			attribute.Bool("async", false),
			attribute.Bool("keep_open", !closeMemfd),
		),
	)
	defer span.End()

	// On error paths the memfd is closed only when this call owns it.
	closeOwned := func() error {
		if closeMemfd {
			return memfd.Close()
		}

		return nil
	}

	cache, err := NewCache(int64(dirty.GetCardinality())*blockSize, blockSize, filePath, false)
	if err != nil {
		return nil, errors.Join(err, closeOwned())
	}
	if err := copyFromMemfd(ctx, cache, memfd, dirty, blockSize); err != nil {
		return nil, errors.Join(err, closeOwned(), cache.Close())
	}
	if closeMemfd {
		if err := memfd.Close(); err != nil {
			return nil, errors.Join(fmt.Errorf("close memfd: %w", err), cache.Close())
		}
	}

	return cache, nil
}

// copyMemfdWorkers and copyMemfdSegment split the copy of the memfd into the
// cache: the pages of the cache file fault in one by one, so a few copies at
// once finish sooner than one.
const (
	copyMemfdWorkers = 4
	copyMemfdSegment = 16 << 20
)

// E2B_MEMFD_COPY_PWRITE=1 copies the memfd into the cache file with pwrite.
// Writing through the mapping faults on every 4K page of the cache file, and
// XFS's page_mkwrite also takes the ilock for delayed allocation: 4096 times
// per 16 MiB segment, contending with the page-filling threads of resumes
// during concurrent pauses. A 16 MiB memmove also cannot be preempted by the Go
// runtime and holds up the GC stop-the-world. pwrite enters the kernel only
// once per segment and writes the same page cache, so what the mapping reads is
// unchanged.
var memfdCopyPwrite = os.Getenv("E2B_MEMFD_COPY_PWRITE") == "1"

// E2B_MEMFD_COPY_SPLICE=1 replaces the pwrite into the cache file with a
// vmsplice of the memfd mapping into a pipe and a splice from the pipe into
// the file. The pipe only references the memfd pages and the splice copies
// them into the page cache with the kernel's memcpy, skipping the copy from
// user memory that pwrite does: on Kunpeng 950 one thread moves ~12.8 GB/s into
// a fresh XFS file that way against ~3.2 GB/s with pwrite. A segment that
// fails is written again with pwrite, also when E2B_MEMFD_COPY_PWRITE is off.
var memfdCopySplice = os.Getenv("E2B_MEMFD_COPY_SPLICE") == "1"

// E2B_MEMFD_COPY_SPLICE_MAX bounds how many exports splice at once (0, the
// default, means no bound). Splicing moves the pages four times faster than
// pwrite, so the exports that start during a burst of pauses run alongside
// the pauses still in flight: 100 concurrent pauses got about 30% slower.
// Exports above the bound stay on pwrite.
var memfdCopySpliceMax = func() int64 {
	if n, err := strconv.ParseInt(os.Getenv("E2B_MEMFD_COPY_SPLICE_MAX"), 10, 64); err == nil && n > 0 {
		return n
	}

	return 0
}()

// spliceAllowed reports whether an export that is the n-th in flight may splice.
func spliceAllowed(n int64) bool {
	return memfdCopySplice && (memfdCopySpliceMax == 0 || n <= memfdCopySpliceMax)
}

type spliceUnboundedKey struct{}

// WithSpliceUnbounded marks ctx so a memfd export under it splices whenever E2B_MEMFD_COPY_SPLICE is
// on, regardless of E2B_MEMFD_COPY_SPLICE_MAX. It still counts as in flight, so the exports that
// are bounded (pause) fall back to pwrite sooner. Meant for an export the guest waits on, such as
// the synchronous copy of an in-place checkpoint.
func WithSpliceUnbounded(ctx context.Context) context.Context {
	return context.WithValue(ctx, spliceUnboundedKey{}, true)
}

func spliceUnbounded(ctx context.Context) bool {
	v, _ := ctx.Value(spliceUnboundedKey{}).(bool)

	return v
}

// splicePipeSize is the pipe capacity asked for per spliced segment; the
// kernel's default 64 KiB pipe still works, with more syscalls.
const splicePipeSize = 1 << 20

var (
	memfdExportsInFlight atomic.Int64
	copySplicedLogged    sync.Once
	copySpliceFailLogged sync.Once
)

// spliceWriteAt writes src to f at off through a pipe and reports whether
// all of it was written.
func spliceWriteAt(ctx context.Context, f *os.File, src []byte, off int64) bool {
	err := spliceCopy(f, src, off)
	if err != nil {
		fallback.Note(ctx, "block.memfd_splice", fallback.Errno(err))
		copySpliceFailLogged.Do(func() {
			logger.L().Warn(ctx, "memfd copy splice failed; falling back to pwrite", zap.Int("bytes", len(src)), zap.Error(err))
		})

		return false
	}
	copySplicedLogged.Do(func() {
		logger.L().Info(ctx, "memfd copy through splice", zap.Int("bytes", len(src)))
	})

	return true
}

func spliceCopy(f *os.File, src []byte, off int64) error {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		return fmt.Errorf("pipe: %w", err)
	}
	defer unix.Close(p[0])
	defer unix.Close(p[1])

	size := 64 << 10
	if n, err := unix.FcntlInt(uintptr(p[1]), unix.F_SETPIPE_SZ, splicePipeSize); err == nil {
		size = n
	}

	rc, err := f.SyscallConn()
	if err != nil {
		return fmt.Errorf("raw conn: %w", err)
	}
	var copyErr error
	// RawWrite holds the write lock of f for the whole callback, so the splices
	// of copyFromMemfd's workers into one cache file run one at a time. The
	// kernel serializes buffered writes to one inode (i_rwsem) anyway, so
	// rc.Control would not make them parallel: the workers only copy in
	// parallel through the mapping; on this path and with pwrite they overlap
	// only on slicing the memfd and marking segments cached.
	if err := rc.Write(func(out uintptr) bool {
		copyErr = spliceLoop(int(out), p, size, src, off)

		return true
	}); err != nil {
		return fmt.Errorf("raw write: %w", err)
	}

	return copyErr
}

func spliceLoop(out int, p [2]int, size int, src []byte, off int64) error {
	for done := 0; done < len(src); {
		iov := []unix.Iovec{{Base: &src[done]}}
		iov[0].SetLen(min(size, len(src)-done))
		in, err := unix.Vmsplice(p[1], iov, 0)
		if err != nil {
			return fmt.Errorf("vmsplice at %d: %w", done, err)
		}
		for left := in; left > 0; {
			dst := off + int64(done)
			w, err := unix.Splice(p[0], nil, out, &dst, left, unix.SPLICE_F_MOVE)
			if err != nil {
				return fmt.Errorf("splice at %d: %w", done, err)
			}
			if w == 0 {
				return fmt.Errorf("splice at %d: no progress", done)
			}
			left -= int(w)
			done += int(w)
		}
	}

	return nil
}

// copyMemfdChunk bounds one memmove so a GC stop-the-world does not wait for a
// whole segment, same reason as the NUMA mirror fill.
const copyMemfdChunk = 4 << 20

// copyFromMemfd copies the dirty blocks of memfd into cache in segments of
// copyMemfdSegment on copyMemfdWorkers workers, writing with vmsplice or
// pwrite where those are on (E2B_MEMFD_COPY_*), on the sandbox's home node.
func copyFromMemfd(ctx context.Context, cache *Cache, memfd *Memfd, dirty *roaring.Bitmap, blockSize int64) error {
	maxSize := max(1, copyMemfdSegment/blockSize) * blockSize

	type segment struct{ from, to, size int64 }
	var segments []segment
	var cacheOff int64
	for r := range BitsetRanges(dirty, blockSize) {
		for start := r.Start; start < r.Start+r.Size; start += maxSize {
			size := min(maxSize, r.Start+r.Size-start)
			segments = append(segments, segment{from: start, to: cacheOff, size: size})
			cacheOff += size
		}
	}

	splice := memfdCopySplice
	if memfdCopySplice && memfdCopySpliceMax > 0 && len(segments) > 0 {
		n := memfdExportsInFlight.Add(1)
		defer memfdExportsInFlight.Add(-1)
		splice = spliceAllowed(n) || (memfdCopySplice && spliceUnbounded(ctx))
		if !splice {
			fallback.Note(ctx, "block.memfd_splice", "busy")
		}
	}

	// SPLICE also writes through the file and falls back to pwrite, so it
	// needs the file even when PWRITE is not set.
	var out *os.File
	if (memfdCopyPwrite || memfdCopySplice) && len(segments) > 0 {
		f, err := os.OpenFile(cache.filePath, os.O_WRONLY, 0)
		if err != nil {
			return fmt.Errorf("open cache file for pwrite: %w", err)
		}
		defer f.Close()

		out = f
	}

	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(copyMemfdWorkers)

	for _, seg := range segments {
		eg.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			defer numaspread.Pin(ctx)()

			src, err := memfd.Slice(seg.from, seg.size)
			if err != nil {
				return fmt.Errorf("memfd slice [%d,%d): %w", seg.from, seg.from+seg.size, err)
			}

			switch {
			case out != nil && splice && spliceWriteAt(ctx, out, src, seg.to):
			case out != nil:
				if _, err := out.WriteAt(src, seg.to); err != nil {
					return fmt.Errorf("pwrite cache [%d,%d): %w", seg.to, seg.to+seg.size, err)
				}
			default:
				copy((*cache.mmap)[seg.to:seg.to+seg.size], src)
			}
			cache.setIsCached(seg.to, seg.size)

			return nil
		})
	}

	return eg.Wait()
}

// MemfdCache wraps a Cache populated from a memfd on a background
// goroutine. Reads block on the copy via Wait. Once it finishes, runCopy
// closes the memfd (releasing the hugetlb pages — potentially tens of GB)
// and reads delegate to the embedded Cache.
type MemfdCache struct {
	// cache is set before ready resolves: up front, or after the comparison
	// when unchanged blocks are skipped on the copy goroutine.
	cache     *Cache
	blockSize int64
	cancel    context.CancelFunc
	ready     *utils.SetOnce[struct{}]
	done      *utils.SetOnce[struct{}]

	// urgent is closed by Expedite once a resume waits for this export; the
	// background comparison then takes the slots of the expedited ones
	// instead of those it shares with other exports. Nil unless unchanged blocks are skipped on
	// the copy goroutine.
	urgent     chan struct{}
	urgentOnce sync.Once
}

// Expedite moves the rest of the background comparison from the comparison
// slots shared with other exports (E2B_SKIP_UNCHANGED_MAX_BLOCKS) to those of
// the expedited comparisons (skipUrgentSlots), for a resume from this
// snapshot waits until the comparison is done. It does nothing for an export that compares
// nothing in the background, and it is safe to call more than once and after
// the export ended.
func (m *MemfdCache) Expedite() {
	if m == nil || m.urgent == nil {
		return
	}
	m.urgentOnce.Do(func() { close(m.urgent) })
}

// NewCacheFromMemfdAsync starts the memfd→cache copy on a goroutine so
// Pause can return as soon as the snapshot file + diff metadata are
// written. The returned wrapper takes ownership of memfd; runCopy closes
// it when the copy completes (or is cancelled via Close).
func NewCacheFromMemfdAsync(
	ctx context.Context,
	blockSize int64,
	filePath string,
	memfd *Memfd,
	dirty *roaring.Bitmap,
) (*MemfdCache, error) {
	ctx, span := tracer.Start(ctx, "export-memory-from-memfd",
		trace.WithAttributes(
			attribute.Bool("async", true),
		),
	)
	defer span.End()

	cache, err := NewCache(int64(dirty.GetCardinality())*blockSize, blockSize, filePath, false)
	if err != nil {
		return nil, errors.Join(err, memfd.Close())
	}
	ready := utils.NewSetOnce[struct{}]()
	_ = ready.SetValue(struct{}{})
	done := utils.NewSetOnce[struct{}]()
	if dirty.IsEmpty() {
		if closeErr := memfd.Close(); closeErr != nil {
			return nil, errors.Join(fmt.Errorf("close memfd: %w", closeErr), cache.Close())
		}
		_ = done.SetValue(struct{}{})

		return &MemfdCache{cache: cache, blockSize: blockSize, ready: ready, done: done}, nil
	}

	// Detach from the request context so the copy outlives Pause.
	copyCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	m := &MemfdCache{cache: cache, blockSize: blockSize, cancel: cancel, ready: ready, done: done}

	go m.runCopy(copyCtx, memfd, dirty, blockSize)

	return m, nil
}

// NewCacheFromMemfdAsyncSkipUnchanged is NewCacheFromMemfdAsync that first
// leaves out the dirty blocks still matching base, on the same goroutine, so
// the comparison does not hold the Pause. metaOut resolves with the remaining
// blocks once the comparison is done, before the copy; reads still wait for
// the copy.
func NewCacheFromMemfdAsyncSkipUnchanged(
	ctx context.Context,
	base baseReader,
	blockSize int64,
	filePath string,
	memfd *Memfd,
	input *header.DiffMetadata,
	metaOut *utils.SetOnce[*header.DiffMetadata],
) *MemfdCache {
	// Detach from the request context so the comparison and copy outlive Pause.
	copyCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	m := &MemfdCache{
		blockSize: blockSize,
		cancel:    cancel,
		ready:     utils.NewSetOnce[struct{}](),
		done:      utils.NewSetOnce[struct{}](),
		urgent:    make(chan struct{}),
	}

	go m.runSkipCopy(copyCtx, base, filePath, memfd, input, metaOut)

	return m
}

func (m *MemfdCache) runSkipCopy(
	ctx context.Context,
	base baseReader,
	filePath string,
	memfd *Memfd,
	input *header.DiffMetadata,
	metaOut *utils.SetOnce[*header.DiffMetadata],
) {
	ctx, span := tracer.Start(ctx, "export-memory-from-memfd",
		trace.WithAttributes(
			attribute.Bool("async", true),
			attribute.Bool("skip_unchanged", true),
		),
	)
	defer span.End()

	err := func() error {
		kept := SkipUnchangedBlocksInBackground(ctx, memfd, base, input.Dirty, m.blockSize, m.urgent)

		cache, err := NewCache(int64(kept.GetCardinality())*m.blockSize, m.blockSize, filePath, false)
		if err != nil {
			logSetOnceErr(ctx, "skip-unchanged metaOut", metaOut.SetError(err))
			logSetOnceErr(ctx, "skip-unchanged ready", m.ready.SetError(err))

			return err
		}
		m.cache = cache
		logSetOnceErr(ctx, "skip-unchanged ready", m.ready.SetValue(struct{}{}))
		logSetOnceErr(ctx, "skip-unchanged metaOut", metaOut.SetValue(&header.DiffMetadata{
			Dirty:     kept,
			Empty:     input.Empty,
			BlockSize: m.blockSize,
		}))

		return copyFromMemfd(ctx, cache, memfd, kept, m.blockSize)
	}()
	if closeErr := memfd.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close memfd: %w", closeErr))
	}
	_ = m.done.SetResult(struct{}{}, exportFailure(ctx, filePath, err))
}

func (m *MemfdCache) runCopy(ctx context.Context, memfd *Memfd, dirty *roaring.Bitmap, blockSize int64) {
	err := copyFromMemfd(ctx, m.cache, memfd, dirty, blockSize)
	if closeErr := memfd.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close memfd: %w", closeErr))
	}
	_ = m.done.SetResult(struct{}{}, exportFailure(ctx, m.cache.filePath, err))
}

// ErrMemoryExportFailed marks a failed background export of the guest memory
// from the memfd into the node-local cache file (ENOSPC, EIO, a failed
// comparison read). The export runs once and its result is latched: every
// later read of the diff and every upload attempt gets the same error, so a
// retry cannot help.
var ErrMemoryExportFailed = errors.New("memory export to the local cache failed")

var exportFailedCounter = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block").
	Int64Counter("orchestrator.memfd.export_failed",
		metric.WithDescription("Background memory exports from the memfd into the local cache that failed")))

// exportFailure marks err, the result of a background memory export into
// path, as ErrMemoryExportFailed, and logs and counts it when it happens. A
// cancelled export (the cache was closed) is not a failure and is returned as
// it is.
func exportFailure(ctx context.Context, path string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	exportFailedCounter.Add(ctx, 1)
	logger.L().Error(ctx, "memory export to the local cache failed", zap.String("path", path), zap.Error(err))

	return fmt.Errorf("%w: %w", ErrMemoryExportFailed, err)
}

// Wait blocks until the background copy completes (or ctx is cancelled).
func (m *MemfdCache) Wait(ctx context.Context) error {
	_, err := m.done.WaitWithContext(ctx)

	return err
}

// Ready reports, without waiting, whether the background copy into the cache
// file is over, so that Wait (and FileSize) would return at once.
func (m *MemfdCache) Ready() bool {
	if m == nil || m.done == nil {
		return true
	}
	select {
	case <-m.done.Done:
		return true
	default:
		return false
	}
}

func (m *MemfdCache) ReadAt(b []byte, off int64) (int, error) {
	if err := m.Wait(context.Background()); err != nil {
		return 0, err
	}

	return m.cache.ReadAt(b, off)
}

func (m *MemfdCache) Slice(off, length int64) ([]byte, error) {
	if err := m.Wait(context.Background()); err != nil {
		return nil, err
	}

	return m.cache.Slice(off, length)
}

func (m *MemfdCache) Close() error {
	if m.cancel != nil {
		m.cancel()
		<-m.done.Done
	}
	if m.cache == nil {
		// The skip-unchanged copy stopped before it created the cache.
		return nil
	}

	return m.cache.Close()
}

func (m *MemfdCache) Path(ctx context.Context) (string, error) {
	if err := m.Wait(ctx); err != nil {
		return "", err
	}

	return m.cache.filePath, nil
}

func (m *MemfdCache) FileSize(ctx context.Context) (int64, error) {
	if err := m.Wait(ctx); err != nil {
		return 0, err
	}

	return m.cache.FileSize(ctx)
}

func (m *MemfdCache) BlockSize() int64 { return m.blockSize }

func (m *MemfdCache) Size() (int64, error) {
	if _, err := m.ready.WaitWithContext(context.Background()); err != nil {
		return 0, err
	}

	return m.cache.Size()
}

// DedupedMemfdCache runs compare+drain on a goroutine; metaOut resolves
// after compare, reads against the cache block on done until drain finishes.
//
// When inflight serving is enabled, reads are served directly from the
// still-mapped memfd during the drain window instead of blocking on done, so a
// resume overlapping the pause is not delayed by the dedup drain.
type DedupedMemfdCache struct {
	outPath string
	cancel  context.CancelFunc
	done    *utils.SetOnce[*Cache]

	inflight bool
	// swapped is resolved by MarkSwapped once the local template has swapped
	// off the provisional header onto the deduped one. runDedup waits on it
	// (bounded) before releasing the memfd, so a provisional read can't hit a
	// released memfd during the compare→swap window (which outlives the drain
	// when the dirty set is small and the parent header is fragmented).
	swapped *utils.SetOnce[struct{}]
	// mu guards memfd + index. memfd is non-nil from construction until it is
	// released — after the drain, or, when a provisional header serves from it,
	// after the swap (MarkSwapped) or a grace timeout — closed under the write
	// lock so it can't be unmapped under an in-flight reader. index translates a
	// packed diff-storage offset back to the absolute memfd offset.
	mu    sync.RWMutex
	memfd *Memfd
	index packedIndex
}

// memfdSwapGrace bounds how long runDedup keeps the memfd mapped waiting for the
// provisional→deduped header swap, so a failed or absent swap can't leak the
// mapping. The swap normally completes before the drain does (it only waits on
// the compare), so this grace is a backstop, not the common path.
const memfdSwapGrace = 30 * time.Second

// swapGraceElapsedCounter counts memfd releases that fell back to the grace
// timeout because no swap signal arrived. Expected to be ~0 (the swap normally
// signals before the drain finishes); a nonzero rate means swaps are being lost
// — e.g. pauses aborting before AddSnapshot spawns the swap goroutine — and the
// memfd (guest-RAM-sized) is being held the full grace on those pauses.
var swapGraceElapsedCounter = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block").
	Int64Counter("orchestrator.memfd.swap_grace_elapsed",
		metric.WithDescription("Dedup memfd releases that timed out on the swap grace without a swap signal")))

// inflightServePagesCounter counts guest pages (header.PageSize units) served
// from the still-mapped memfd during the dedup window. A single serve can copy a
// multi-page contiguous dirty run, so it is incremented by the number of pages
// in the copy, not once per call — otherwise the count would track mapping
// fragmentation rather than pages served. Unlike swapGraceElapsedCounter (a
// failure signal), this is the positive engagement signal: a nonzero rate means
// resumes overlapping an in-flight pause are reading pages from the memfd
// instead of blocking on dedup. The phase label separates the two serving paths.
var inflightServePagesCounter = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block").
	Int64Counter("orchestrator.memfd.inflight_serve_pages",
		metric.WithDescription("Guest pages served from the still-mapped memfd during dedup (in-flight memfd serving)")))

// inflightServe{Provisional,Drain}Attr tag which serving path recorded a page:
// the provisional compare window (ServeMemfd, identity offsets) or the in-flight
// drain window (tryInflightRead, packed offsets). Precomputed as attribute-set
// options so the per-page Add allocates nothing.
var (
	inflightServeProvisionalAttr = metric.WithAttributeSet(attribute.NewSet(attribute.String("phase", "provisional")))
	inflightServeDrainAttr       = metric.WithAttributeSet(attribute.NewSet(attribute.String("phase", "drain")))
)

func NewCacheFromMemfdDeduped(
	ctx context.Context,
	base ReadonlyDevice,
	blockSize int64,
	outPath string,
	memfd *Memfd,
	dirty *roaring.Bitmap,
	bestEffort bool,
	directIO bool,
	budget DedupBudget,
	inputEmpty *roaring.Bitmap,
	metaOut *utils.SetOnce[*header.DiffMetadata],
	inflightServe bool,
) (*DedupedMemfdCache, error) {
	if blockSize%header.PageSize != 0 {
		return nil, fmt.Errorf("diff block size %d not a multiple of dedup page size %d", blockSize, header.PageSize)
	}
	drainCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	d := &DedupedMemfdCache{
		outPath:  outPath,
		cancel:   cancel,
		done:     utils.NewSetOnce[*Cache](),
		swapped:  utils.NewSetOnce[struct{}](),
		inflight: inflightServe,
		// Publish the memfd up front (guarded by mu) so a provisional-header
		// resume can serve dirty pages via ServeMemfd during the compare window,
		// before metaOut/the deduped header resolves. runDedup frees it under mu
		// after the drain.
		memfd: memfd,
	}
	go d.runDedup(drainCtx, base, blockSize, memfd, dirty, bestEffort, directIO, budget, inputEmpty, metaOut)

	return d, nil
}

// packedSeg maps a contiguous run of the packed diff artifact back to its
// absolute (device) memfd offset. absStart+delta is the memfd offset for a
// read at packedStart+delta.
type packedSeg struct {
	packedStart int64
	absStart    int64
	length      int64
}

// packedIndex is the ascending-by-packedStart list of dirty runs. It mirrors
// the packing done by dedupDrain (BitsetRanges over pageDirty at PageSize) and
// the BuildStorageOffset assignment in header.CreateMapping, so a packed
// offset resolves to the same absolute offset the deduped header would map to.
type packedIndex []packedSeg

func buildPackedIndex(pageDirty *roaring.Bitmap) packedIndex {
	var idx packedIndex
	var packed int64
	for r := range BitsetRanges(pageDirty, header.PageSize) {
		idx = append(idx, packedSeg{packedStart: packed, absStart: r.Start, length: r.Size})
		packed += r.Size
	}

	return idx
}

// translate maps [off, off+length) in packed space to an absolute memfd offset.
// It only succeeds when the whole range lies in a single dirty run (which is
// always the case for a single build.File read segment); otherwise the caller
// falls back to waiting for the drained cache.
func (idx packedIndex) translate(off, length int64) (int64, bool) {
	lo, hi := 0, len(idx)
	for lo < hi {
		mid := (lo + hi) / 2
		if idx[mid].packedStart+idx[mid].length <= off {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo >= len(idx) {
		return 0, false
	}
	seg := idx[lo]
	if off < seg.packedStart || off+length > seg.packedStart+seg.length {
		return 0, false
	}

	return seg.absStart + (off - seg.packedStart), true
}

func (d *DedupedMemfdCache) runDedup(
	ctx context.Context,
	base ReadonlyDevice,
	blockSize int64,
	memfd *Memfd,
	dirty *roaring.Bitmap,
	bestEffort, directIO bool,
	budget DedupBudget,
	inputEmpty *roaring.Bitmap,
	metaOut *utils.SetOnce[*header.DiffMetadata],
) {
	ctx, span := tracer.Start(ctx, "dedup-pages")
	defer span.End()

	src := func(absOff int64) ([]byte, error) { return memfd.Slice(absOff, blockSize) }

	compareStart := time.Now()
	var plan *dedupPlan
	err := RunFaultSafe(ctx, func() error {
		var compareErr error
		plan, compareErr = dedupCompare(ctx, src, base, dirty, blockSize, bestEffort, budget)

		return compareErr
	})
	compareDur := time.Since(compareStart)
	if err != nil {
		logSetOnceErr(ctx, "dedup metaOut", metaOut.SetError(err))
		logSetOnceErr(ctx, "dedup done", d.done.SetError(exportFailure(ctx, d.outPath, errors.Join(err, d.releaseMemfd()))))

		return
	}

	// Capture the scan-only zero count before inputEmpty is merged in place:
	// dedup.empty_pages must report content-detected zeros, not whole-VM
	// empties (cloning the bitmap to preserve it would be too expensive).
	scanEmptyPages := int64(plan.pageEmpty.GetCardinality())
	if inputEmpty != nil {
		ratio := uint64(blockSize / header.PageSize)
		for start, end := range inputEmpty.Ranges() {
			plan.pageEmpty.AddRange(uint64(start)*ratio, end*ratio)
		}
	}
	meta := &header.DiffMetadata{Dirty: plan.pageDirty, Empty: plan.pageEmpty, BlockSize: header.PageSize}
	// Whole-VM empty set recorded in the header (scan zeros + inputEmpty).
	telemetry.SetAttributes(ctx,
		attribute.Int64("dedup.header_empty_pages", int64(plan.pageEmpty.GetCardinality())))

	// Publish the packed→absolute index BEFORE resolving metaOut. metaOut
	// resolving unblocks the deduped-header build and the subsequent SwapHeader,
	// after which reads route to this diff and rely on the index; installing it
	// first guarantees tryInflightRead never sees a nil index post-swap. Reads
	// take mu.RLock; the drain's close below takes mu.Lock, so the memfd is never
	// unmapped under an in-flight reader.
	if d.inflight {
		d.mu.Lock()
		d.index = buildPackedIndex(plan.pageDirty)
		d.memfd = memfd
		d.mu.Unlock()
	}

	logSetOnceErr(ctx, "dedup metaOut", metaOut.SetValue(meta))

	writeStart := time.Now()
	cache, err := dedupDrain(ctx, src, plan.pageDirty, blockSize, d.outPath, directIO)
	writeDur := time.Since(writeStart)

	recordDedupAttrs(ctx, plan, scanEmptyPages, compareDur, writeDur)
	// Resolve the drained cache immediately so upload and post-swap reads don't
	// wait. Then, when inflight serving is active, keep the memfd mapped until the
	// local template swaps off the provisional header (MarkSwapped) so a
	// provisional read never hits a released memfd. The swap only waits on the
	// compare, so it has usually already fired by now; ctx and the grace bound the
	// wait so a failed or absent swap can't leak the mapping. When no provisional
	// source is built, buildProvisionalMemfile calls MarkSwapped up front, so this
	// returns immediately and releases at drain-time like the non-inflight path.
	logSetOnceErr(ctx, "dedup done", d.done.SetResult(cache, exportFailure(ctx, d.outPath, err)))
	if d.inflight {
		select {
		case <-d.swapped.Done:
		case <-ctx.Done():
		case <-time.After(memfdSwapGrace):
			swapGraceElapsedCounter.Add(ctx, 1)
			logger.L().Warn(ctx, "memfd swap grace elapsed; releasing memfd without a swap signal")
		}
	}
	if closeErr := d.releaseMemfd(); closeErr != nil {
		logger.L().Warn(ctx, "close memfd after dedup drain", zap.Error(closeErr))
	}
}

// MarkSwapped signals that the local template has swapped off the provisional
// header, so runDedup can release the memfd it was serving provisional reads
// from. Idempotent; safe to call when no provisional header was ever built.
func (d *DedupedMemfdCache) MarkSwapped() {
	_ = d.swapped.SetValue(struct{}{})
}

// logSetOnceErr warns on a SetOnce.SetValue/SetError failure (i.e. a
// repeated set), which signals a misuse rather than a runtime problem;
// keep going so the original outcome still wins.
func logSetOnceErr(ctx context.Context, what string, err error) {
	if err != nil {
		logger.L().Warn(ctx, "set once already resolved", zap.String("what", what), zap.Error(err))
	}
}

func (d *DedupedMemfdCache) Wait(ctx context.Context) (*Cache, error) {
	return d.done.WaitWithContext(ctx)
}

// Ready is MemfdCache.Ready for a deduplicated export.
func (d *DedupedMemfdCache) Ready() bool {
	if d == nil || d.done == nil {
		return true
	}
	select {
	case <-d.done.Done:
		return true
	default:
		return false
	}
}

// tryInflightRead fills b from the memfd if inflight serving is active and the
// drain has not yet finished. Returns ok=false to fall back to the drained
// cache (inflight disabled, drain done, memfd already closed, or the range
// can't be resolved from a single dirty run).
func (d *DedupedMemfdCache) tryInflightRead(b []byte, off int64) (int, bool) {
	if !d.inflight {
		return 0, false
	}
	// Drain finished: the cache is authoritative, use it.
	select {
	case <-d.done.Done:
		return 0, false
	default:
	}

	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.memfd == nil || d.index == nil {
		return 0, false
	}
	absOff, ok := d.index.translate(off, int64(len(b)))
	if !ok {
		return 0, false
	}
	src, err := d.memfd.Slice(absOff, int64(len(b)))
	if err != nil {
		return 0, false
	}
	copy(b, src)
	inflightServePagesCounter.Add(context.Background(), int64(len(b))/int64(header.PageSize), inflightServeDrainAttr)

	return len(b), true
}

func (d *DedupedMemfdCache) ReadAt(b []byte, off int64) (int, error) {
	if n, ok := d.tryInflightRead(b, off); ok {
		return n, nil
	}

	c, err := d.Wait(context.Background())
	if err != nil {
		return 0, err
	}

	return c.ReadAt(b, off)
}

func (d *DedupedMemfdCache) Slice(off, length int64) ([]byte, error) {
	if d.inflight {
		buf := make([]byte, length)
		if _, ok := d.tryInflightRead(buf, off); ok {
			return buf, nil
		}
	}

	c, err := d.Wait(context.Background())
	if err != nil {
		return nil, err
	}

	return c.Slice(off, length)
}

// releaseMemfd closes the memfd exactly once, under the write lock so it can't
// be unmapped beneath an in-flight ServeMemfd/tryInflightRead reader.
func (d *DedupedMemfdCache) releaseMemfd() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.memfd == nil {
		return nil
	}
	err := d.memfd.Close()
	d.memfd = nil

	return err
}

// ServeMemfd copies [off, off+len(b)) from the still-mapped memfd using
// identity (device) addressing, for a provisional local header that attributes
// dirty pages to the memfd at their device offset. Returns BytesNotAvailableError
// once the memfd has been released (drain finished), so the caller falls back to
// the drained cache via the swapped-in deduped header.
func (d *DedupedMemfdCache) ServeMemfd(b []byte, off int64) (int, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.memfd == nil {
		return 0, BytesNotAvailableError{}
	}
	src, err := d.memfd.Slice(off, int64(len(b)))
	if err != nil {
		return 0, err
	}
	copy(b, src)
	inflightServePagesCounter.Add(context.Background(), int64(len(b))/int64(header.PageSize), inflightServeProvisionalAttr)

	return len(b), nil
}

func (d *DedupedMemfdCache) Close() error {
	d.cancel()
	c, _ := d.done.Wait()
	if c != nil {
		return c.Close()
	}
	_ = os.Remove(d.outPath)

	return nil
}

// MemfdIdentitySource is the provisional local diff source: it serves dirty
// pages from a DedupedMemfdCache's still-mapped memfd at identity (device)
// offsets while dedup runs. It backs a distinct provisional build id; once the
// deduped header is swapped in, reads route to the real build id instead and
// this source is dropped. It is never uploaded.
type MemfdIdentitySource struct {
	d    *DedupedMemfdCache
	size int64
}

func NewMemfdIdentitySource(d *DedupedMemfdCache, size int64) *MemfdIdentitySource {
	return &MemfdIdentitySource{d: d, size: size}
}

func (s *MemfdIdentitySource) ReadAt(b []byte, off int64) (int, error) { return s.d.ServeMemfd(b, off) }

func (s *MemfdIdentitySource) Slice(off, length int64) ([]byte, error) {
	b := make([]byte, length)
	if _, err := s.d.ServeMemfd(b, off); err != nil {
		return nil, err
	}

	return b, nil
}

// IsCached reports the range as resident while the memfd is mapped. It satisfies
// the CachePeeker contract for callers that hold a *MemfdIdentitySource directly
// (e.g. the block-level tests). Note the wrapping *build.localDiff does not
// promote this method, so build.File.IsCached does not reach it today.
func (s *MemfdIdentitySource) IsCached(_ context.Context, off, length int64) bool {
	s.d.mu.RLock()
	defer s.d.mu.RUnlock()

	return s.d.memfd != nil && off >= 0 && off+length <= s.size
}

func (s *MemfdIdentitySource) Size() (int64, error) { return s.size, nil }
func (s *MemfdIdentitySource) BlockSize() int64     { return header.PageSize }
func (s *MemfdIdentitySource) Close() error         { return nil }

// FileSize reports the on-disk cache footprint, which is zero: this source wraps
// a still-mapped memfd, not a file in the cache directory, and evicting it frees
// no disk bytes. Returning the logical size here would inflate the DiffStore's
// disk-eviction accounting by ~guest-RAM bytes for a phantom entry.
func (s *MemfdIdentitySource) FileSize(context.Context) (int64, error) { return 0, nil }

// Path has no meaning for a memfd-backed source; it is local-only and never
// uploaded, so the upload path (which needs a file path) must never reach it.
func (s *MemfdIdentitySource) Path(context.Context) (string, error) {
	return "", errors.New("provisional memfd source has no path")
}

func (d *DedupedMemfdCache) Path(ctx context.Context) (string, error) {
	c, err := d.Wait(ctx)
	if err != nil {
		return "", err
	}

	return c.filePath, nil
}

func (d *DedupedMemfdCache) FileSize(ctx context.Context) (int64, error) {
	c, err := d.Wait(ctx)
	if err != nil {
		return 0, err
	}

	return c.FileSize(ctx)
}

func (d *DedupedMemfdCache) BlockSize() int64 { return header.PageSize }
func (d *DedupedMemfdCache) Size() (int64, error) {
	c, err := d.Wait(context.Background())
	if err != nil {
		return 0, err
	}

	return c.Size()
}

// pwritevAll writes the iovecs at off, handling EINTR and short writes by
// advancing through the list (slicing the first partially-written entry).
// Callers (drainIovs) keep |iovs| ≤ IOV_MAX. iovs is mutated in place.
func pwritevAll(fd int, off int64, iovs [][]byte) error {
	for len(iovs) > 0 {
		for len(iovs) > 0 && len(iovs[0]) == 0 {
			iovs = iovs[1:]
		}
		if len(iovs) == 0 {
			return nil
		}

		n, err := unix.Pwritev(fd, iovs, off)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("pwritev: no progress, %d iovec(s) remaining", len(iovs))
		}

		off += int64(n)
		for n > 0 && len(iovs) > 0 {
			if len(iovs[0]) <= n {
				n -= len(iovs[0])
				iovs = iovs[1:]
			} else {
				iovs[0] = iovs[0][n:]
				n = 0
			}
		}
	}

	return nil
}
