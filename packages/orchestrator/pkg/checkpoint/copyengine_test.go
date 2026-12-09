//go:build linux

package checkpoint

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeBaseDev is a start memory source with the chunker's contract: aligned
// reads of block-sized pieces, content derived from the offset so every
// byte says where it came from.
type fakeBaseDev struct {
	pageSize int64
}

func (d fakeBaseDev) ReadAt(_ context.Context, b []byte, off int64) (int, error) {
	if off%d.pageSize != 0 || int64(len(b))%d.pageSize != 0 {
		return 0, fmt.Errorf("unaligned read at %d of %d", off, len(b))
	}

	for i := range b {
		b[i] = byte(uint64(off)/uint64(d.pageSize) + uint64(i))
	}

	return len(b), nil
}

func (d fakeBaseDev) BlockSize() int64 { return d.pageSize }

// mapSink records a vectorized sink's pieces by offset; WriteAt is the
// fallback no vectorized caller should take, so it fails the test loudly.
// Workers call it in parallel, so the record is lock-guarded.
type mapSink struct {
	mu       sync.Mutex
	written  map[int64][]byte
	vecCalls int
}

func newMapSink() *mapSink { return &mapSink{written: map[int64][]byte{}} }

func (s *mapSink) WriteAt(b []byte, off int64) error {
	return fmt.Errorf("mapSink WriteAt fallback used with %d bytes at %d", len(b), off)
}

func (s *mapSink) WriteVec(pieces [][]byte, offs []int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.vecCalls++

	for i := range pieces {
		if prev, ok := s.written[offs[i]]; ok {
			if !bytes.Equal(prev, pieces[i]) {
				return fmt.Errorf("conflicting write at offset %d", offs[i])
			}

			continue
		}

		cp := make([]byte, len(pieces[i]))
		copy(cp, pieces[i])
		s.written[offs[i]] = cp
	}

	return nil
}

// image flattens the record into a zeroed guest-memory image, so wanted
// pages and untouched holes can both be checked against it.
func (s *mapSink) image(numPages uint64, pageSize uint64) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]byte, numPages*pageSize)
	for off, b := range s.written {
		copy(out[off:], b)
	}

	return out
}

// writeTestChain builds a chain of two diff checkpoints over a common
// sandbox with the given bitmaps and per-page content in their mem diffs,
// and returns the entries in chain order (newest first).
func writeTestChain(t *testing.T, numPages uint64, pageSize uint64, bitmaps [2]*dirtyBitmap) []*Entry {
	t.Helper()

	store, err := NewStore(t.TempDir())
	require.NoError(t, err)

	// Two checkpoints under one sandbox; the parent is the root so the
	// chain is [child, root], newest first.
	parent, err := store.Prepare("lifecycle", "", "")
	require.NoError(t, err)

	write := func(e *Entry, bm *dirtyBitmap, tag byte) {
		t.Helper()

		require.NoError(t, os.WriteFile(e.TempSnapfile(), []byte("snapshot"), 0600))

		data := make([]byte, numPages*pageSize)
		for p := uint64(0); p < numPages; p++ {
			if bm.contains(p) {
				fill := byte(uint64(tag) + p%251)
				for i := uint64(0); i < pageSize; i++ {
					data[p*pageSize+i] = fill
				}
			}
		}
		require.NoError(t, os.WriteFile(e.TempMemDiff(), data, 0600))
		require.NoError(t, bm.writeTo(e.TempMemBitmap()))

		require.NoError(t, store.Commit(e, MemModeIncremental, nil))
	}

	write(parent, bitmaps[1], byte(200))
	store.SetBaseToEntry(parent)

	child, err := store.Prepare("lifecycle", "", parent.ID)
	require.NoError(t, err)
	write(child, bitmaps[0], byte(100))
	store.SetBaseToEntry(child)

	return []*Entry{child, parent}
}

// expectedContent resolves every page the way the engine must: the newest
// chain bitmap holding the page serves it, else the start memory source.
func expectedContent(numPages uint64, pageSize uint64, revert *dirtyBitmap, chain []*Entry, chainBitmaps []*dirtyBitmap, baseDev fakeBaseDev) map[uint64][]byte {
	t := map[uint64][]byte{}

	// One read per source: the diffs are tens of megabytes and the page
	// loop is thousands of pages.
	diffs := make([][]byte, len(chain))
	for i, e := range chain {
		data, err := os.ReadFile(e.MemDiff)
		if err != nil {
			panic(err)
		}
		diffs[i] = data
	}

	scratch := make([]byte, pageSize)
	for p := uint64(0); p < numPages; p++ {
		if !revert.contains(p) {
			continue
		}

		content := make([]byte, pageSize)
		src := -1
		for i, bm := range chainBitmaps {
			if bm.contains(p) {
				src = i
				break
			}
		}

		switch {
		case src < 0:
			_, _ = baseDev.ReadAt(context.Background(), scratch, int64(p*pageSize))
			copy(content, scratch)
		default:
			copy(content, diffs[src][p*pageSize:(p+1)*pageSize])
		}

		t[p] = content
	}

	return t
}

// TestCopyEngineScatteredSerial exercises the serial path end to end: a
// small scattered revert set resolved from all three kinds of source — the
// newest diff, an older diff, and the start memory source — with the
// vectorized sink and the file sink agreeing byte for byte.
func TestCopyEngineScatteredSerial(t *testing.T) {
	const (
		numPages = 64
		pageSize = uint64(4096)
	)

	// Child covers pages 0-3 and 10; parent covers 0-9 and 40. Pages 11
	// and 41 are only in the start source.
	childBM := &dirtyBitmap{pageSize: pageSize, numPages: numPages, words: make([]uint64, 1)}
	for _, p := range []uint64{0, 1, 2, 3, 10} {
		childBM.words[0] |= 1 << p
	}
	parentBM := &dirtyBitmap{pageSize: pageSize, numPages: numPages, words: make([]uint64, 1)}
	for _, p := range []uint64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 40} {
		parentBM.words[0] |= 1 << p
	}

	chain := writeTestChain(t, numPages, pageSize, [2]*dirtyBitmap{childBM, parentBM})
	chainBitmaps := []*dirtyBitmap{childBM, parentBM}

	// The revert set: scattered pages across all three sources, with gaps
	// between them.
	revert := &dirtyBitmap{pageSize: pageSize, numPages: numPages, words: make([]uint64, 1)}
	for _, p := range []uint64{0, 2, 4, 6, 9, 10, 11, 41, 63} {
		revert.words[0] |= 1 << p
	}

	baseDev := fakeBaseDev{pageSize: int64(pageSize)}
	want := expectedContent(numPages, pageSize, revert, chain, chainBitmaps, baseDev)

	// The vectorized sink must land exactly the wanted bytes — every set
	// page from its resolved source, every hole untouched — with no
	// fallback to WriteAt.
	vec := newMapSink()
	require.NoError(t, writeRevertMem(t.Context(), vec, revert, chain, chainBitmaps, baseDev, nil))
	require.Positive(t, vec.vecCalls)

	image := vec.image(numPages, pageSize)
	for p := uint64(0); p < numPages; p++ {
		if content, ok := want[p]; ok {
			require.Equal(t, content, image[p*pageSize:(p+1)*pageSize], "page %d via vectorized sink", p)
		} else {
			require.Equal(t, make([]byte, pageSize), image[p*pageSize:(p+1)*pageSize], "hole page %d must stay untouched", p)
		}
	}

	// The file sink must agree byte for byte: same set, same content, at
	// the flat offsets.
	dir := t.TempDir()
	memPath := filepath.Join(dir, "revert_mem")
	require.NoError(t, writeRevertMemFile(t.Context(), memPath, revert, chain, chainBitmaps, baseDev, nil))
	data, err := os.ReadFile(memPath)
	require.NoError(t, err)
	require.Len(t, data, int(numPages*pageSize))
	for p, content := range want {
		require.Equal(t, content, data[p*pageSize:(p+1)*pageSize], "page %d content via file sink", p)
	}
}

// TestCopyEngineParallelVectorized drives the parallel path: a revert set
// past the parallel threshold, mixing a long contiguous run with thousands
// of scattered pages, so the workers split real work and the batches carry
// many pieces per syscall. The two sinks must still agree byte for byte.
func TestCopyEngineParallelVectorized(t *testing.T) {
	const (
		numPages = 6144 // 24MB of guest memory
		pageSize = uint64(4096)
	)

	// Child covers a contiguous early range; everything else resolves to
	// the parent.
	childBM := &dirtyBitmap{pageSize: pageSize, numPages: numPages, words: make([]uint64, numPages/64)}
	for p := uint64(0); p < 2048; p++ {
		childBM.words[p/64] |= 1 << (p % 64)
	}
	parentBM := &dirtyBitmap{pageSize: pageSize, numPages: numPages, words: make([]uint64, numPages/64)}
	for p := uint64(0); p < numPages; p++ {
		parentBM.words[p/64] |= 1 << (p % 64)
	}

	chain := writeTestChain(t, numPages, pageSize, [2]*dirtyBitmap{childBM, parentBM})
	chainBitmaps := []*dirtyBitmap{childBM, parentBM}

	// The revert set: every odd page (3072 scattered single-page runs) plus
	// a contiguous 4096-page run past 1024 — 5120 pages, 20MB, well over
	// the parallel threshold and the run cap.
	revert := &dirtyBitmap{pageSize: pageSize, numPages: numPages, words: make([]uint64, numPages/64)}
	for p := uint64(0); p < numPages; p++ {
		if p%2 == 1 || (p >= 1024 && p < 1024+4096) {
			revert.words[p/64] |= 1 << (p % 64)
		}
	}

	baseDev := fakeBaseDev{pageSize: int64(pageSize)}
	want := expectedContent(numPages, pageSize, revert, chain, chainBitmaps, baseDev)

	vec := newMapSink()
	require.NoError(t, writeRevertMem(t.Context(), vec, revert, chain, chainBitmaps, baseDev, nil))
	require.Positive(t, vec.vecCalls)
	image := vec.image(numPages, pageSize)
	for p := uint64(0); p < numPages; p++ {
		if content, ok := want[p]; ok {
			require.Equal(t, content, image[p*pageSize:(p+1)*pageSize], "page %d via vectorized sink", p)
		} else {
			require.Equal(t, make([]byte, pageSize), image[p*pageSize:(p+1)*pageSize], "hole page %d must stay untouched", p)
		}
	}

	dir := t.TempDir()
	memPath := filepath.Join(dir, "revert_mem")
	require.NoError(t, writeRevertMemFile(t.Context(), memPath, revert, chain, chainBitmaps, baseDev, nil))
	data, err := os.ReadFile(memPath)
	require.NoError(t, err)
	require.Len(t, data, int(numPages*pageSize))
	for p, content := range want {
		require.Equal(t, content, data[p*pageSize:(p+1)*pageSize], "page %d content via file sink", p)
	}
}

// TestScanCopyPlanUnits pins the run semantics: runs break on gaps and on
// source changes, long runs split at the extent cap, and trailing bits
// beyond numPages are ignored the way the old page walk ignored them.
func TestScanCopyPlanUnits(t *testing.T) {
	const pageSize = uint64(4096)

	build := func(numPages uint64, setPages ...uint64) *dirtyBitmap {
		b := &dirtyBitmap{pageSize: pageSize, numPages: numPages, words: make([]uint64, (numPages+63)/64)}
		for _, p := range setPages {
			b.words[p/64] |= 1 << (p % 64)
		}
		return b
	}

	// A contiguous run through the cap, a gap, then two scattered pages.
	numPages := uint64(3000)
	revert := build(numPages, append(func() []uint64 {
		all := make([]uint64, 2100)
		for i := range all {
			all[i] = uint64(i)
		}
		return all
	}(), 2500, 2999)...)

	// Two sources: the first holds the early pages, the second everything.
	// Units expected: [0,1024), [1024,2048), [2048,2100) all src 0; the
	// scattered 2500 and 2999 are src 1 singletons.
	first := build(numPages, func() []uint64 {
		all := make([]uint64, 2100)
		for i := range all {
			all[i] = uint64(i)
		}
		return all
	}()...)
	second := build(numPages, func() []uint64 {
		all := make([]uint64, numPages)
		for i := range all {
			all[i] = uint64(i)
		}
		return all
	}()...)

	units := scanCopyPlan(revert, []*dirtyBitmap{first, second})

	want := []copyUnit{
		{startPage: 0, pages: 1024, src: 0},
		{startPage: 1024, pages: 1024, src: 0},
		{startPage: 2048, pages: 52, src: 0},
		{startPage: 2500, pages: 1, src: 1},
		{startPage: 2999, pages: 1, src: 1},
	}
	require.Equal(t, want, units)

	// Trailing bits of the last word, past numPages, must be ignored.
	tail := &dirtyBitmap{pageSize: pageSize, numPages: 5, words: []uint64{^uint64(0)}}
	units = scanCopyPlan(tail, []*dirtyBitmap{tail})
	require.Equal(t, []copyUnit{{startPage: 0, pages: 5, src: 0}}, units)
}
