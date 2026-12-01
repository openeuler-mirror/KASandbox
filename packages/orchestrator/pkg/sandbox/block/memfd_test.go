//go:build linux

package block

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func newTestMemfd(t *testing.T, size int64) (memfd *Memfd, data []byte) {
	t.Helper()

	fd, err := unix.MemfdCreate("test", 0)
	require.NoError(t, err)
	require.NoError(t, unix.Ftruncate(fd, size))

	data = make([]byte, size)
	_, err = rand.Read(data)
	require.NoError(t, err)

	_, err = unix.Pwrite(fd, data, 0)
	require.NoError(t, err)

	memfd, err = NewFromFd(fd)
	require.NoError(t, err)

	return memfd, data
}

// fullDirty returns a bitmap marking every block in [0, size/blockSize) dirty.
func fullDirty(size, blockSize int64) *roaring.Bitmap {
	b := roaring.New()
	b.AddRange(0, uint64(size/blockSize))

	return b
}

// fakeOriginalDevice satisfies ReadonlyDevice over a fixed byte buffer.
// Tracks Slice/ReadAt calls so dedup tests can assert fast-path skipping.
type fakeOriginalDevice struct {
	data  []byte
	hdr   *header.Header // optional; nil disables the dedup fast paths
	reads int
}

func (f *fakeOriginalDevice) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	f.reads++
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}

	return n, nil
}

func (f *fakeOriginalDevice) Slice(_ context.Context, off, length int64) ([]byte, error) {
	f.reads++
	if off+length > int64(len(f.data)) {
		return nil, io.EOF
	}

	return f.data[off : off+length], nil
}

func (f *fakeOriginalDevice) Size(context.Context) (int64, error) { return int64(len(f.data)), nil }
func (f *fakeOriginalDevice) Close() error                        { return nil }
func (f *fakeOriginalDevice) BlockSize() int64                    { return int64(header.PageSize) }
func (f *fakeOriginalDevice) Header() *header.Header              { return f.hdr }
func (f *fakeOriginalDevice) SwapHeader(*header.Header)           {}

// erroringOriginalDevice returns sentinel from every ReadAt and Slice.
type erroringOriginalDevice struct {
	fakeOriginalDevice

	err error
}

func (e *erroringOriginalDevice) ReadAt(context.Context, []byte, int64) (int, error) {
	return 0, e.err
}

func (e *erroringOriginalDevice) Slice(context.Context, int64, int64) ([]byte, error) {
	return nil, e.err
}

// peekingOriginalDevice wraps fakeOriginalDevice with a programmable
// CachePeeker implementation, so dedup best-effort tests can force a
// "uncached" answer without touching real chunkers.
type peekingOriginalDevice struct {
	fakeOriginalDevice

	cached bool
}

func (p *peekingOriginalDevice) IsCached(context.Context, int64, int64) bool { return p.cached }

// pwritevAll must concatenate non-contiguous iovecs at off and survive a
// kernel short-write (the helper retries with the remaining tail).
func TestPwritevAllConcatenatesIovecs(t *testing.T) {
	t.Parallel()

	path := t.TempDir() + "/out"
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	a := bytes.Repeat([]byte{0xAA}, 13)
	b := bytes.Repeat([]byte{0xBB}, 7)
	c := bytes.Repeat([]byte{0xCC}, 5)

	require.NoError(t, pwritevAll(int(f.Fd()), 42, [][]byte{a, b, c}))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	expected := append(append(make([]byte, 42), a...), append(b, c...)...)
	require.Equal(t, expected, got)
}

func TestNewCacheFromMemfd_NonAdjacentBlocks(t *testing.T) {
	t.Parallel()

	pageSize := int64(header.PageSize)
	memfd, expected := newTestMemfd(t, pageSize*6)

	// Non-adjacent blocks: BitsetRanges emits three separate ranges; the
	// cache packs them in iteration order.
	dirty := roaring.New()
	dirty.AddMany([]uint32{0, 2, 5})

	cache, err := NewCacheFromMemfd(t.Context(), pageSize, t.TempDir()+"/cache", memfd, dirty)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	for i, srcBlock := range []int64{0, 2, 5} {
		got := make([]byte, pageSize)
		_, err := cache.ReadAt(got, int64(i)*pageSize)
		require.NoError(t, err)
		require.Equal(t, expected[srcBlock*pageSize:(srcBlock+1)*pageSize], got)
	}
}

// Regression: the copy loop used to index src[srcOff:...] with srcOff in
// guest-absolute space, panicking when the first range started past zero.
func TestNewCacheFromMemfd_NonZeroRangeStart(t *testing.T) {
	t.Parallel()

	pageSize := int64(header.PageSize)
	memfd, expected := newTestMemfd(t, pageSize*8)

	dirty := roaring.New()
	dirty.AddMany([]uint32{3, 4})

	cache, err := NewCacheFromMemfd(t.Context(), pageSize, t.TempDir()+"/cache", memfd, dirty)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	got := make([]byte, pageSize*2)
	_, err = cache.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, expected[pageSize*3:pageSize*5], got)
}

// A run longer than one copy segment is split across the workers; the
// segments land in order in the cache.
func TestNewCacheFromMemfd_SegmentedRuns(t *testing.T) {
	t.Parallel()

	blockSize := int64(header.HugepageSize)
	memfd, expected := newTestMemfd(t, blockSize*24)

	// Blocks 1..19 form a run of 38 MiB (three segments), block 22 a separate one.
	dirty := roaring.New()
	dirty.AddRange(1, 20)
	dirty.Add(22)

	cache, err := NewCacheFromMemfd(t.Context(), blockSize, t.TempDir()+"/cache", memfd, dirty)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	got := make([]byte, blockSize*19)
	_, err = cache.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, expected[blockSize:blockSize*20], got)

	last := make([]byte, blockSize)
	_, err = cache.ReadAt(last, blockSize*19)
	require.NoError(t, err)
	require.Equal(t, expected[blockSize*22:blockSize*23], last)
}

// The comparison runs on the copy goroutine: metaOut carries only the changed
// blocks, and the cache packs them in order.
func TestNewCacheFromMemfdAsyncSkipUnchanged(t *testing.T) {
	t.Parallel()

	pageSize := int64(header.PageSize)
	memfd, data := newTestMemfd(t, pageSize*6)

	// Blocks 1 and 3 still match the parent, blocks 0, 2 and 4 changed.
	parent := append([]byte(nil), data...)
	for _, b := range []int64{0, 2, 4} {
		parent[b*pageSize] ^= 0xff
	}

	ctx, cancel := context.WithCancel(t.Context())
	metaOut := utils.NewSetOnce[*header.DiffMetadata]()
	input := &header.DiffMetadata{Dirty: roaring.BitmapOf(0, 1, 2, 3, 4), Empty: roaring.BitmapOf(5), BlockSize: pageSize}
	cache := NewCacheFromMemfdAsyncSkipUnchanged(ctx, baseView{data: parent}, pageSize, t.TempDir()+"/cache", memfd, input, metaOut)
	// The work is detached from the request context.
	cancel()
	t.Cleanup(func() { _ = cache.Close() })

	assert.Equal(t, pageSize, cache.BlockSize())

	meta, err := metaOut.WaitWithContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []uint32{0, 2, 4}, meta.Dirty.ToArray())
	assert.Equal(t, []uint32{5}, meta.Empty.ToArray())
	assert.Equal(t, []uint32{0, 1, 2, 3, 4}, input.Dirty.ToArray(), "the input is not modified")

	size, err := cache.Size()
	require.NoError(t, err)
	assert.Equal(t, 3*pageSize, size)

	for i, srcBlock := range []int64{0, 2, 4} {
		got := make([]byte, pageSize)
		_, err := cache.ReadAt(got, int64(i)*pageSize)
		require.NoError(t, err)
		require.Equal(t, data[srcBlock*pageSize:(srcBlock+1)*pageSize], got)
	}
}

// Async: the copy detaches from the request context (cancelling the parent
// ctx doesn't abort it). After Wait the file on disk has the full payload.
func TestNewCacheFromMemfdAsync_DetachesAndFlushes(t *testing.T) {
	t.Parallel()

	pageSize := int64(header.PageSize)
	numPages := uint32(16)
	memfd, expected := newTestMemfd(t, pageSize*int64(numPages))

	dirty := roaring.New()
	dirty.AddRange(0, uint64(numPages))

	ctx, cancel := context.WithCancel(t.Context())
	cachePath := t.TempDir() + "/cache"
	cache, err := NewCacheFromMemfdAsync(ctx, pageSize, cachePath, memfd, dirty)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	cancel()
	require.NoError(t, cache.Wait(t.Context()))

	fromFile, err := os.ReadFile(cachePath)
	require.NoError(t, err)
	require.Equal(t, expected, fromFile)
}

// Compare detaches: the header future resolves only after the goroutine
// runs, and the deduped cache (after Wait) holds only pages that differ.
func TestNewCacheFromMemfdDeduped_DetachesCompareAndDrain(t *testing.T) {
	t.Parallel()

	pageSize := int64(header.PageSize)
	numPages := uint32(8)
	size := pageSize * int64(numPages)

	memfd, srcData := newTestMemfd(t, size)
	baseData := make([]byte, size)
	copy(baseData, srcData)
	for _, p := range []uint32{1, 4} {
		off := int64(p) * pageSize
		for i := range pageSize {
			baseData[off+i] ^= 0xFF
		}
	}

	dirty := roaring.New()
	dirty.AddRange(0, uint64(numPages))

	ctx, cancel := context.WithCancel(t.Context())
	cachePath := t.TempDir() + "/dedup-async"
	metaOut := utils.NewSetOnce[*header.DiffMetadata]()
	cache, err := NewCacheFromMemfdDeduped(
		ctx, &fakeOriginalDevice{data: baseData}, pageSize, cachePath, memfd, dirty, false, false,
		DedupBudget{}, nil, metaOut, false,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	cancel()

	meta, err := metaOut.WaitWithContext(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 2, meta.Dirty.GetCardinality())

	_, err = cache.Wait(t.Context())
	require.NoError(t, err)

	got := make([]byte, pageSize*2)
	_, err = cache.ReadAt(got, 0)
	require.NoError(t, err)
	expected := append([]byte{}, srcData[pageSize:pageSize*2]...)
	expected = append(expected, srcData[pageSize*4:pageSize*5]...)
	require.Equal(t, expected, got)
}

// buildPackedIndex.translate maps a packed diff offset back to the absolute
// memfd offset for the dirty run it belongs to, and refuses ranges that cross
// a run boundary or fall outside any run.
func TestPackedIndexTranslate(t *testing.T) {
	t.Parallel()

	ps := int64(header.PageSize)
	// Dirty pages 0, 2, 5 pack contiguously as seg0=[0,ps)->abs 0,
	// seg1=[ps,2ps)->abs 2ps, seg2=[2ps,3ps)->abs 5ps.
	dirty := roaring.New()
	dirty.AddMany([]uint32{0, 2, 5})
	idx := buildPackedIndex(dirty)

	for _, tc := range []struct{ packed, abs int64 }{{0, 0}, {ps, 2 * ps}, {2 * ps, 5 * ps}} {
		abs, ok := idx.translate(tc.packed, ps)
		require.True(t, ok)
		require.Equal(t, tc.abs, abs)
	}

	// A range spanning two runs can't be served from one contiguous memfd span.
	_, ok := idx.translate(0, 2*ps)
	require.False(t, ok)
	// Past the last run.
	_, ok = idx.translate(3*ps, ps)
	require.False(t, ok)
}

// While the drain is in progress (done unresolved), reads are served from the
// still-mapped memfd via the packed→absolute index; once done resolves the
// inflight path is bypassed in favor of the drained cache.
func TestDedupedMemfdCache_InflightServesFromMemfd(t *testing.T) {
	t.Parallel()

	ps := int64(header.PageSize)
	memfd, data := newTestMemfd(t, ps*6)
	t.Cleanup(func() { _ = memfd.Close() })

	// Non-adjacent dirty set so packed offsets differ from absolute offsets.
	dirty := roaring.New()
	dirty.AddMany([]uint32{0, 2, 5})

	// Construct the post-compare, pre-drain state directly (no goroutine): the
	// memfd + index are published and done is unresolved.
	d := &DedupedMemfdCache{
		done:     utils.NewSetOnce[*Cache](),
		inflight: true,
		memfd:    memfd,
		index:    buildPackedIndex(dirty),
	}

	// ReadAt at packed offsets resolves to the right absolute memfd pages.
	for i, srcPage := range []int64{0, 2, 5} {
		got := make([]byte, ps)
		n, err := d.ReadAt(got, int64(i)*ps)
		require.NoError(t, err)
		require.Equal(t, int(ps), n)
		require.Equal(t, data[srcPage*ps:(srcPage+1)*ps], got)
	}

	// Slice takes the same path and returns a copy of the memfd bytes.
	s, err := d.Slice(ps, ps) // packed page 1 -> absolute page 2
	require.NoError(t, err)
	require.Equal(t, data[2*ps:3*ps], s)

	// Once the drain resolves done, the inflight path is bypassed.
	require.NoError(t, d.done.SetValue(nil))
	_, ok := d.tryInflightRead(make([]byte, ps), 0)
	require.False(t, ok)
}

// Pages served from the memfd increment inflight_serve_pages by the page count
// (not once per call) and are tagged by phase: the drain-window path
// (tryInflightRead, via ReadAt/Slice) as "drain", the provisional compare-window
// path (ServeMemfd) as "provisional". A read bypassed after the drain resolves
// must not be counted.
//
//nolint:paralleltest // swaps the package-level inflightServePagesCounter
func TestDedupedMemfdCache_InflightServeMetric(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	prev := inflightServePagesCounter
	inflightServePagesCounter = utils.Must(mp.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block").
		Int64Counter("orchestrator.memfd.inflight_serve_pages"))
	t.Cleanup(func() { inflightServePagesCounter = prev })

	ps := int64(header.PageSize)
	memfd, _ := newTestMemfd(t, ps*6)
	t.Cleanup(func() { _ = memfd.Close() })

	dirty := roaring.New()
	dirty.AddMany([]uint32{0, 2, 5})

	d := &DedupedMemfdCache{
		done:     utils.NewSetOnce[*Cache](),
		inflight: true,
		memfd:    memfd,
		index:    buildPackedIndex(dirty),
	}

	// Drain-window path (tryInflightRead via ReadAt/Slice): 3 ReadAt + 1 Slice,
	// each one page → 4 pages tagged phase=drain.
	for i := range 3 {
		_, err := d.ReadAt(make([]byte, ps), int64(i)*ps)
		require.NoError(t, err)
	}
	_, err := d.Slice(ps, ps)
	require.NoError(t, err)

	// Provisional compare-window path (ServeMemfd): a two-page serve then a
	// one-page serve → 3 pages tagged phase=provisional, across 2 calls. The
	// two-page call proves pages are counted per page, not once per call.
	_, err = d.ServeMemfd(make([]byte, 2*ps), 0)
	require.NoError(t, err)
	_, err = d.ServeMemfd(make([]byte, ps), ps)
	require.NoError(t, err)

	// A read bypassed after the drain resolves is not served from the memfd.
	require.NoError(t, d.done.SetValue(nil))
	_, ok := d.tryInflightRead(make([]byte, ps), 0)
	require.False(t, ok)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	byPhase := collectCounterByPhase(t, rm, "orchestrator.memfd.inflight_serve_pages")
	assert.Equal(t, int64(4), byPhase["drain"], "drain pages: 3 ReadAt + 1 Slice")
	assert.Equal(t, int64(3), byPhase["provisional"], "provisional pages: a 2-page serve + a 1-page serve")
}

// collectCounterByPhase totals a named int64 monotonic-sum metric's datapoints
// keyed by their "phase" label value.
func collectCounterByPhase(t *testing.T, rm metricdata.ResourceMetrics, name string) map[string]int64 {
	t.Helper()

	out := map[string]int64{}
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			found = true
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "metric %q is not an int64 sum", name)
			for _, dp := range sum.DataPoints {
				phase, ok := dp.Attributes.Value("phase")
				require.True(t, ok, "datapoint missing phase attribute")
				out[phase.AsString()] += dp.Value
			}
		}
	}
	require.True(t, found, "metric %q not found in collected metrics", name)

	return out
}

// End-to-end: drive a real dedup goroutine with inflight serving on and hammer
// tryInflightRead from many goroutines across the drain window and the
// memfd->cache handover. Every served read must return the correct bytes, and
// under -race the drain's memfd close must never unmap beneath an in-flight
// reader. Base is all zeros so every (random) source page stays in the diff:
// the deduped dirty set is the full range and packed offsets equal absolute.
// TestDedupedMemfdCache_MemfdHeldUntilSwap covers the swap/release ordering: with
// inflight serving active, the memfd stays mapped past the drain — past the point
// the drained cache resolves — until MarkSwapped fires, so a provisional read
// served via ServeMemfd never hits a released memfd during the compare→swap
// window (which outlives the drain for a small dirty set + fragmented parent).
// Before the fix the memfd was closed immediately after the drain.
func TestDedupedMemfdCache_MemfdHeldUntilSwap(t *testing.T) {
	t.Parallel()

	ps := int64(header.PageSize)
	const numPages = 64
	size := ps * numPages

	memfd, srcData := newTestMemfd(t, size)
	base := &fakeOriginalDevice{data: make([]byte, size)} // all-zero base → every dirty page kept
	dirty := roaring.New()
	dirty.AddRange(0, numPages)

	metaOut := utils.NewSetOnce[*header.DiffMetadata]()
	cache, err := NewCacheFromMemfdDeduped(
		t.Context(), base, ps, t.TempDir()+"/dedup-held", memfd, dirty,
		false, false, DedupBudget{}, nil, metaOut, true,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	// The drained cache resolves once the drain completes...
	_, err = cache.Wait(t.Context())
	require.NoError(t, err)

	// ...but the memfd is still mapped (held for a pending provisional swap), so a
	// provisional identity read still returns the page bytes.
	buf := make([]byte, ps)
	n, err := cache.ServeMemfd(buf, 3*ps)
	require.NoError(t, err)
	require.Equal(t, int(ps), n)
	require.Equal(t, srcData[3*ps:4*ps], buf)

	// Once the swap is signaled the memfd is released and provisional reads
	// fail. The release runs on the drain goroutine, which parallel tests in
	// this package can starve on a loaded runner — the window is generous for
	// that reason (the poll exits early on success).
	cache.MarkSwapped()
	require.Eventually(t, func() bool {
		_, e := cache.ServeMemfd(buf, 3*ps)
		var bna BytesNotAvailableError

		return errors.As(e, &bna)
	}, 15*time.Second, 5*time.Millisecond)
}

func TestDedupedMemfdCache_InflightConcurrentDrainRace(t *testing.T) {
	t.Parallel()

	ps := int64(header.PageSize)
	const numPages = 4096
	size := ps * numPages

	memfd, srcData := newTestMemfd(t, size)
	base := &fakeOriginalDevice{data: make([]byte, size)}

	dirty := roaring.New()
	dirty.AddRange(0, numPages)

	metaOut := utils.NewSetOnce[*header.DiffMetadata]()
	cache, err := NewCacheFromMemfdDeduped(
		t.Context(), base, ps, t.TempDir()+"/dedup-concurrent", memfd, dirty,
		false, false, DedupBudget{}, nil, metaOut, true,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cache.Close() })

	var wg sync.WaitGroup
	stop := make(chan struct{})
	errCh := make(chan error, 16)
	for g := range 8 {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			buf := make([]byte, ps)
			for i := seed; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				page := int64(i % numPages)
				n, ok := cache.tryInflightRead(buf, page*ps)
				if ok && (n != int(ps) || !bytes.Equal(buf, srcData[page*ps:(page+1)*ps])) {
					errCh <- fmt.Errorf("inflight page %d mismatch", page)

					return
				}
				runtime.Gosched()
			}
		}(g)
	}

	// Let compare+drain complete (memfd closes, done resolves) under reader load.
	_, err = cache.Wait(t.Context())
	require.NoError(t, err)

	// Post-handover: every page reads correctly from the drained cache.
	buf := make([]byte, ps)
	for page := range int64(numPages) {
		_, rErr := cache.ReadAt(buf, page*ps)
		require.NoError(t, rErr)
		require.Equal(t, srcData[page*ps:(page+1)*ps], buf)
	}

	close(stop)
	wg.Wait()
	select {
	case e := <-errCh:
		t.Fatal(e)
	default:
	}
}

// MemfdIdentitySource serves dirty pages from the memfd at identity offsets
// while it is mapped, and reports BytesNotAvailableError once it is released so
// the caller falls back to the drained cache (via the swapped-in deduped header).
func TestMemfdIdentitySource_ServesThenReleases(t *testing.T) {
	t.Parallel()

	ps := int64(header.PageSize)
	memfd, data := newTestMemfd(t, ps*4)
	d := &DedupedMemfdCache{done: utils.NewSetOnce[*Cache](), memfd: memfd}
	src := NewMemfdIdentitySource(d, ps*4)

	for _, page := range []int64{0, 2, 3} {
		b := make([]byte, ps)
		n, err := src.ReadAt(b, page*ps)
		require.NoError(t, err)
		require.Equal(t, int(ps), n)
		require.Equal(t, data[page*ps:(page+1)*ps], b)
	}
	// Slice takes the same identity path and returns a copy of the memfd bytes.
	sl, err := src.Slice(2*ps, ps)
	require.NoError(t, err)
	require.Equal(t, data[2*ps:3*ps], sl)
	require.True(t, src.IsCached(t.Context(), 0, ps*4))

	require.NoError(t, d.releaseMemfd())

	var bna BytesNotAvailableError
	_, err = src.ReadAt(make([]byte, ps), 0)
	require.ErrorAs(t, err, &bna)
	_, err = src.Slice(0, ps)
	require.ErrorAs(t, err, &bna)
	require.False(t, src.IsCached(t.Context(), 0, ps))
}

// TestNewCacheFromMemfdKeepOpen pins the ownership contract the in-place
// checkpoint depends on: the KeepOpen constructor borrows the memfd instead of
// consuming it, so the running VM's memory backing stays readable afterwards.
// The closing constructor is then run over the SAME memfd to prove the fd
// survived the first call.
func TestNewCacheFromMemfdKeepOpen(t *testing.T) {
	t.Parallel()

	pageSize := int64(header.PageSize)
	size := pageSize * 4
	memfd, expected := newTestMemfd(t, size)

	dirty := fullDirty(size, pageSize)

	kept, err := NewCacheFromMemfdKeepOpen(t.Context(), pageSize, t.TempDir()+"/kept", memfd, dirty)
	require.NoError(t, err)
	t.Cleanup(func() { _ = kept.Close() })

	got := make([]byte, size)
	_, err = kept.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, expected, got)

	// The memfd must still be alive: the consuming constructor reads it again
	// (and closes it, matching production where a later destroy-path pause
	// takes ownership).
	second, err := NewCacheFromMemfd(t.Context(), pageSize, t.TempDir()+"/second", memfd, dirty)
	require.NoError(t, err, "memfd must remain readable after the KeepOpen constructor")
	t.Cleanup(func() { _ = second.Close() })

	got2 := make([]byte, size)
	_, err = second.ReadAt(got2, 0)
	require.NoError(t, err)
	require.Equal(t, expected, got2)
}

func TestSpliceCopyWritesAtOffset(t *testing.T) {
	t.Parallel()

	const off = 4096
	src := make([]byte, 3*splicePipeSize+12345)
	_, err := rand.Read(src)
	require.NoError(t, err)

	f, err := os.CreateTemp(t.TempDir(), "splice")
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Truncate(off+int64(len(src))+off))

	require.NoError(t, spliceCopy(f, src, off))

	got := make([]byte, len(src)+2*off)
	_, err = f.ReadAt(got, 0)
	require.NoError(t, err)
	assert.Equal(t, make([]byte, off), got[:off], "bytes before the offset must stay untouched")
	assert.True(t, bytes.Equal(src, got[off:off+len(src)]), "spliced bytes differ from the source")
	assert.Equal(t, make([]byte, off), got[off+len(src):], "bytes after the copy must stay untouched")
}

func TestSpliceAllowedHonoursTheBound(t *testing.T) {
	oldSplice, oldMax := memfdCopySplice, memfdCopySpliceMax
	t.Cleanup(func() { memfdCopySplice, memfdCopySpliceMax = oldSplice, oldMax })

	memfdCopySplice, memfdCopySpliceMax = false, 0
	assert.False(t, spliceAllowed(1), "splice is off")

	memfdCopySplice, memfdCopySpliceMax = true, 0
	assert.True(t, spliceAllowed(100), "no bound")

	memfdCopySplice, memfdCopySpliceMax = true, 8
	assert.True(t, spliceAllowed(8))
	assert.False(t, spliceAllowed(9))
}

// The memfd export copy as the production configuration runs it
// (E2B_MEMFD_COPY_PWRITE=1, E2B_MEMFD_COPY_SPLICE=1,
// E2B_MEMFD_COPY_SPLICE_MAX=10): the other tests only run the default copy
// through the mapping, so the pwrite and splice branches, the fallback from
// splice to pwrite and a full disk were never executed by a unit test.

func setMemfdCopyMode(t *testing.T, pwrite, splice bool, spliceMax int64) {
	t.Helper()
	op, os, om := memfdCopyPwrite, memfdCopySplice, memfdCopySpliceMax
	t.Cleanup(func() { memfdCopyPwrite, memfdCopySplice, memfdCopySpliceMax = op, os, om })
	memfdCopyPwrite, memfdCopySplice, memfdCopySpliceMax = pwrite, splice, spliceMax
}

// Every copy mode produces the same packed cache: a run longer than one 16 MiB
// segment, a run starting past zero, and single blocks.
//
//nolint:paralleltest // replaces the package's copy switches
func TestMemfdExportEveryCopyMode(t *testing.T) {
	blockSize := int64(header.HugepageSize)
	for _, mode := range []struct {
		name           string
		pwrite, splice bool
		max            int64
		inFlight       int64
	}{
		{"mmap", false, false, 0, 0},
		{"pwrite", true, false, 0, 0},
		{"splice", false, true, 0, 0},
		{"splice+pwrite", true, true, 10, 0},
		{"splice over its bound falls back to pwrite", true, true, 10, 50},
	} {
		t.Run(mode.name, func(t *testing.T) {
			setMemfdCopyMode(t, mode.pwrite, mode.splice, mode.max)
			memfdExportsInFlight.Add(mode.inFlight)
			defer memfdExportsInFlight.Add(-mode.inFlight)

			memfd, expected := newTestMemfd(t, blockSize*40)
			dirty := roaring.New()
			dirty.AddRange(1, 20) // more than one segment
			dirty.Add(22)
			dirty.AddRange(30, 33)

			cache, err := NewCacheFromMemfdAsync(t.Context(), blockSize, t.TempDir()+"/cache", memfd, dirty)
			require.NoError(t, err)
			t.Cleanup(func() { _ = cache.Close() })
			require.NoError(t, cache.Wait(t.Context()))

			var off int64
			for _, b := range dirty.ToArray() {
				got := make([]byte, blockSize)
				_, err := cache.ReadAt(got, off)
				require.NoError(t, err)
				require.Equal(t, expected[int64(b)*blockSize:int64(b+1)*blockSize], got, "block %d", b)
				off += blockSize
			}
		})
	}
}

// A full disk fails the copy with ENOSPC, in every mode that writes through the
// file, instead of a cache that reads as zeros, and no failed segment is
// marked cached. The mapping copy would take SIGBUS instead, which is why it
// is not run here.
//
//nolint:paralleltest // replaces the package's copy switches
func TestMemfdExportFullDisk(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skipf("no /dev/full on this host: %v", err)
	}
	blockSize := int64(header.HugepageSize)
	for _, mode := range []struct {
		name           string
		pwrite, splice bool
	}{
		{"pwrite", true, false},
		{"splice then pwrite", true, true},
		{"splice alone also falls back to pwrite", false, true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			setMemfdCopyMode(t, mode.pwrite, mode.splice, 0)

			memfd, _ := newTestMemfd(t, blockSize*20)
			t.Cleanup(func() { _ = memfd.Close() })
			dirty := roaring.New()
			dirty.AddRange(0, 18)

			dir := t.TempDir()
			cache, err := NewCache(int64(dirty.GetCardinality())*blockSize, blockSize, dir+"/cache", false)
			require.NoError(t, err)
			t.Cleanup(func() { _ = cache.Close() })
			// /dev/full answers every write with ENOSPC, as a full cache disk.
			// The cache writes through a link to it: Cache.Close removes its
			// file, and run as root it removed the device node itself.
			full := dir + "/full"
			require.NoError(t, os.Symlink("/dev/full", full))
			cache.filePath = full

			err = copyFromMemfd(context.Background(), cache, memfd, dirty, blockSize)
			require.ErrorIs(t, err, unix.ENOSPC)
			require.False(t, cache.isCached(0, int64(dirty.GetCardinality())*blockSize),
				"a failed copy must not mark the whole cache as cached")

			// The export marks it as a failed export, which the upload does
			// not retry (ErrMemoryExportFailed).
			require.ErrorIs(t, exportFailure(t.Context(), cache.filePath, err), ErrMemoryExportFailed)
		})
	}
}

func TestExportFailureMarksTheLatchedError(t *testing.T) {
	t.Parallel()

	require.NoError(t, exportFailure(t.Context(), "memfile", nil))

	cancelled := fmt.Errorf("copy: %w", context.Canceled)
	require.Same(t, cancelled, exportFailure(t.Context(), "memfile", cancelled), "a closed cache is not a failure")
	require.NotErrorIs(t, exportFailure(t.Context(), "memfile", cancelled), ErrMemoryExportFailed)

	for _, cause := range []error{unix.ENOSPC, unix.EIO, errors.Join(unix.EIO, errors.New("close memfd: bad fd"))} {
		err := exportFailure(t.Context(), "memfile", fmt.Errorf("pwrite: %w", cause))
		require.ErrorIs(t, err, ErrMemoryExportFailed)
		require.ErrorIs(t, err, cause, "the cause stays visible")
	}
}
