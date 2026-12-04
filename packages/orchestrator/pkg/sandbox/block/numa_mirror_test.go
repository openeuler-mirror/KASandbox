//go:build linux

package block

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type fakeDevice struct {
	ReadonlyDevice

	data []byte
}

func (f *fakeDevice) Size(context.Context) (int64, error) { return int64(len(f.data)), nil }

func (f *fakeDevice) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	return copy(p, f.data[off:]), nil
}

func (f *fakeDevice) Slice(_ context.Context, off, length int64) ([]byte, error) {
	return f.data[off : off+length], nil
}

// flakyDevice fails or reads short on demand, and records the longest read.
type flakyDevice struct {
	fakeDevice

	fail, short bool
	maxRead     int
}

func (f *flakyDevice) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if f.fail {
		return 0, errors.New("not readable")
	}
	f.maxRead = max(f.maxRead, len(p))
	if f.short {
		p = p[:len(p)/2]
	}

	return f.fakeDevice.ReadAt(ctx, p, off)
}

func enableMirrorForTest(t *testing.T) {
	t.Helper()
	mirrorEnabled = true
	t.Cleanup(func() {
		if mir := mirrorState.Swap(nil); mir != nil {
			mir.unmap()
		}
		mirrorRetryAt.Store(0)
		mirrorEnabled = false
	})
}

func waitMirror(t *testing.T, buildID string) *deviceMirror {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if mir := mirrorState.Load(); mir != nil && mir.buildID == buildID {
			return mir
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Skip("the per-node mirror could not be built on this host")

	return nil
}

func firstPage(t *testing.T, d ReadonlyDevice, off int64) []byte {
	t.Helper()
	got, err := d.Slice(t.Context(), off, 4096)
	require.NoError(t, err)

	return got
}

func TestNodeMirrorServesOnlyItsOwnBuild(t *testing.T) {
	enableMirrorForTest(t)
	size := int64(4 << 20)
	a := &fakeDevice{data: bytes.Repeat([]byte{0xaa}, int(size))}
	b := &fakeDevice{data: bytes.Repeat([]byte{0xbb}, int(size))}
	ma, mb := WrapNodeMirror(a, "a"), WrapNodeMirror(b, "b")
	require.Equal(t, a.data[:4096], firstPage(t, ma, 0))
	mirA := waitMirror(t, "a")
	require.Equal(t, b.data[:4096], firstPage(t, mb, 0), "a build must never be served another build's mirror")
	time.Sleep(50 * time.Millisecond)
	require.Same(t, mirA, mirrorState.Load(), "a mirror in use is kept")
	// Build a loaded again is a new device; its data differs only to show that the read comes from the mirror.
	reloaded := WrapNodeMirror(&fakeDevice{data: bytes.Repeat([]byte{0xcc}, int(size))}, "a")
	require.Equal(t, a.data[:4096], firstPage(t, reloaded, size-4096))
	mirA.lastUse.Store(mirrorNow() - int64(2*mirrorIdle))
	firstPage(t, mb, 0)
	waitMirror(t, "b")
	require.Equal(t, b.data[:4096], firstPage(t, mb, 0), "an idle mirror is replaced")
}

func TestFillMirror(t *testing.T) {
	size := 2*mirrorChunk + 12345
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i * 7)
	}
	src := &flakyDevice{fakeDevice: fakeDevice{data: data}}
	buf := make([]byte, size)
	require.NoError(t, fillMirror(src, buf))
	require.Equal(t, data, buf)
	require.LessOrEqual(t, int64(src.maxRead), mirrorChunk)
	src.short = true
	require.ErrorIs(t, fillMirror(src, buf), io.ErrUnexpectedEOF)
}

func TestSkipUnchangedBlocksComparesAgainstTheMirror(t *testing.T) {
	mirrorEnabled = true
	t.Cleanup(func() {
		mirrorState.Store(nil)
		mirrorEnabled = false
	})
	guest, parent := testMemory(4, 2)
	mirrorState.Store(&deviceMirror{buildID: "a", size: int64(len(parent.data)), bufs: [][]byte{parent.data}})
	// The device cannot be read, so only the mirror can show a block as unchanged.
	base := WrapNodeMirror(&flakyDevice{fail: true}, "a")
	kept := SkipUnchangedBlocks(t.Context(), guest, base, roaring.BitmapOf(0, 1, 2, 3), skipTestBlock)
	require.Equal(t, []uint32{2}, kept.ToArray())
	other := WrapNodeMirror(&flakyDevice{fail: true}, "b")
	kept = SkipUnchangedBlocks(t.Context(), guest, other, roaring.BitmapOf(0, 1, 2, 3), skipTestBlock)
	require.Equal(t, []uint32{0, 1, 2, 3}, kept.ToArray())
}

func TestMirrorSliceUsesAnotherNodesCopy(t *testing.T) {
	data := []byte("0123456789abcdef")
	// No copy on the nodes this test can run on, one on node 63.
	bufs := make([][]byte, 64)
	bufs[63] = data
	saved := mirrorState.Swap(&deviceMirror{buildID: "n", size: int64(len(data)), bufs: bufs})
	t.Cleanup(func() { mirrorState.Store(saved) })
	got, ok := (&mirroredDevice{buildID: "n"}).mirrorSlice(4, 4)
	require.True(t, ok)
	require.Equal(t, []byte("4567"), got)
}

// Without MADV_POPULATE_READ the check lets the copy run unchecked, so there is nothing to test.
func TestPageFillFromARetiredMirrorFails(t *testing.T) {
	requirePopulate(t)
	page := os.Getpagesize()
	buf, err := unix.Mmap(-1, 0, 2*page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Munmap(buf) })
	buf[0] = 1
	(&deviceMirror{buildID: "old", size: int64(len(buf)), bufs: [][]byte{buf}}).retire()
	// A view into the retired mirror, as a prefetch may still hold one.
	view := buf[:page]
	require.ErrorIs(t, populateSourceForRead(view), unix.EFAULT)
	require.ErrorIs(t, PopulateCopy(anonPages(t, page), view), unix.EFAULT)
	var got byte
	err = RunFaultSafe(t.Context(), func() error {
		got = view[0]

		return nil
	})
	var fault *MemoryFaultError
	require.ErrorAs(t, err, &fault, "read %d", got)
	never := anonPages(t, page)
	require.NoError(t, unix.Mprotect(never, unix.PROT_NONE))
	require.ErrorIs(t, populateSourceForRead(never), unix.EFAULT, "an inaccessible range never touched")
}

//nolint:paralleltest // replaces the process-wide mirror and its hooks
func TestMirrorReleasedUnderMemoryPressure(t *testing.T) {
	savedState, savedRetry := mirrorState.Load(), mirrorRetryAt.Load()
	savedAvail, savedRetire := memAvailable, retireMirrorLater
	t.Cleanup(func() {
		mirrorState.Store(savedState)
		mirrorRetryAt.Store(savedRetry)
		memAvailable, retireMirrorLater = savedAvail, savedRetire
	})
	const size = 1 << 20
	mir := &deviceMirror{buildID: "pressure", size: size, bufs: [][]byte{make([]byte, 1), nil, make([]byte, 1)}}
	mirrorState.Store(mir)
	var retired []*deviceMirror
	retireMirrorLater = func(m *deviceMirror) { retired = append(retired, m) }
	var avail int64 = 2 * size
	memAvailable = func() (int64, error) { return avail, nil }
	require.False(t, releaseMirrorUnderPressure(mir), "two copies, as much available")
	require.Same(t, mir, mirrorState.Load())
	avail = 2*size - 1
	require.True(t, releaseMirrorUnderPressure(mir))
	require.Nil(t, mirrorState.Load())
	require.Equal(t, []*deviceMirror{mir}, retired)
	require.Greater(t, mirrorRetryAt.Load(), mirrorNow(), "no mirror for a while")
	require.False(t, releaseMirrorUnderPressure(mir), "released once")
	require.Len(t, retired, 1)
}
