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

	"github.com/RoaringBitmap/roaring/v2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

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
	m := &MemfdCache{cancel: cancel, done: utils.NewSetOnce[struct{}](), memfdCacheExt: memfdCacheExt{
		blockSize: blockSize,
		ready:     utils.NewSetOnce[struct{}](),
		urgent:    make(chan struct{}),
	}}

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
	_ = m.done.SetResult(struct{}{}, exportFailure(ctx, filePath, err)) // memfd_export_err_ext.go
}

// memfdCacheExt holds the MemfdCache fields this tree adds.
type memfdCacheExt struct {
	// cache is set before ready resolves: up front, or after the comparison
	// when unchanged blocks are skipped on the copy goroutine.
	blockSize int64
	ready     *utils.SetOnce[struct{}]

	// urgent is closed by Expedite once a resume waits for this export; the
	// background comparison then takes the slots of the expedited ones
	// instead of those it shares with other exports. Nil unless unchanged blocks are skipped on
	// the copy goroutine.
	urgent     chan struct{}
	urgentOnce sync.Once
}

// copyFromMemfdSegments is copyFromMemfd in segments of copyMemfdSegment on
// copyMemfdWorkers workers, writing with vmsplice or pwrite where
// those are on (E2B_MEMFD_COPY_*), on the sandbox's home node.
func copyFromMemfdSegments(ctx context.Context, cache *Cache, memfd *Memfd, dirty *roaring.Bitmap, blockSize int64) error {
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
