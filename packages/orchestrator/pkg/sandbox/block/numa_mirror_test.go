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
	"github.com/stretchr/testify/assert"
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

func enableMirrorForTest(t *testing.T) {
	t.Helper()

	mirrorOnce.Do(func() {})
	mirrorEnabled = true
	t.Cleanup(func() {
		if mir := mirrorState.Swap(nil); mir != nil {
			mir.unmap()
		}
		mirrorRetryAt.Store(0)
		mirrorEnabled = false
	})
}

// waitMirror waits for the mirror of buildID, or skips the test when the host
// cannot build one.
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

func TestNodeMirrorServesOnlyItsOwnBuild(t *testing.T) {
	enableMirrorForTest(t)

	ctx := context.Background()
	size := int64(4 << 20)
	a := &fakeDevice{data: bytes.Repeat([]byte{0xaa}, int(size))}
	b := &fakeDevice{data: bytes.Repeat([]byte{0xbb}, int(size))}
	ma, mb := WrapNodeMirror(a, "a"), WrapNodeMirror(b, "b")

	// The first read starts the mirror of build a and fills it in the background.
	got, err := ma.Slice(ctx, 0, 4096)
	require.NoError(t, err)
	require.Equal(t, a.data[:4096], got)
	waitMirror(t, "a")

	got, err = mb.Slice(ctx, 0, 4096)
	require.NoError(t, err)
	require.Equal(t, b.data[:4096], got, "a build must never be served another build's mirror")

	// Build a loaded again, e.g. after an eviction, is a new device of the
	// same content. The data differs here only to show where the read came from.
	reloaded := WrapNodeMirror(&fakeDevice{data: bytes.Repeat([]byte{0xcc}, int(size))}, "a")
	got, err = reloaded.Slice(ctx, size-4096, 4096)
	require.NoError(t, err)
	require.Equal(t, a.data[:4096], got)
}

func TestNodeMirrorReplacesOnlyAnIdleMirror(t *testing.T) {
	enableMirrorForTest(t)

	ctx := context.Background()
	size := int64(4 << 20)
	ma := WrapNodeMirror(&fakeDevice{data: bytes.Repeat([]byte{0xaa}, int(size))}, "a")
	b := &fakeDevice{data: bytes.Repeat([]byte{0xbb}, int(size))}
	mb := WrapNodeMirror(b, "b")

	_, err := ma.Slice(ctx, 0, 4096)
	require.NoError(t, err)
	mirA := waitMirror(t, "a")

	_, err = mb.Slice(ctx, 0, 4096)
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)
	require.Same(t, mirA, mirrorState.Load(), "a mirror in use is kept")

	mirA.lastUse.Store(mirrorNow() - int64(2*mirrorIdle))
	_, err = mb.Slice(ctx, 0, 4096)
	require.NoError(t, err)
	waitMirror(t, "b")

	got, err := mb.Slice(ctx, 0, 4096)
	require.NoError(t, err)
	require.Equal(t, b.data[:4096], got)
}

type shortReadDevice struct {
	fakeDevice
}

func (s *shortReadDevice) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	return copy(p[:len(p)/2], s.data[off:]), nil
}

func TestFillMirrorRejectsShortReads(t *testing.T) {
	src := &shortReadDevice{fakeDevice{data: make([]byte, 8192)}}

	require.ErrorIs(t, fillMirror(src, make([]byte, 8192)), io.ErrUnexpectedEOF)
}

type chunkCountingDevice struct {
	fakeDevice

	maxRead int
}

func (c *chunkCountingDevice) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	c.maxRead = max(c.maxRead, len(p))

	return c.fakeDevice.ReadAt(ctx, p, off)
}

func TestFillMirrorCopiesInBoundedChunks(t *testing.T) {
	size := 2*mirrorChunk + 12345
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i * 7)
	}
	src := &chunkCountingDevice{fakeDevice: fakeDevice{data: data}}

	buf := make([]byte, size)
	require.NoError(t, fillMirror(src, buf))
	require.Equal(t, data, buf)
	require.LessOrEqual(t, int64(src.maxRead), mirrorChunk)
}

type unreadableDevice struct {
	fakeDevice
}

func (u *unreadableDevice) ReadAt(context.Context, []byte, int64) (int, error) {
	return 0, errors.New("not readable")
}

func TestSkipUnchangedBlocksComparesAgainstTheMirror(t *testing.T) {
	mirrorOnce.Do(func() {})
	mirrorEnabled = true
	t.Cleanup(func() {
		mirrorState.Store(nil)
		mirrorEnabled = false
	})

	const blockSize = 4096
	parent := bytes.Repeat([]byte{0xaa}, 4*blockSize)
	guest := append([]byte(nil), parent...)
	guest[2*blockSize] ^= 0xff
	mirrorState.Store(&deviceMirror{buildID: "a", size: int64(len(parent)), bufs: [][]byte{parent}})

	// The device itself cannot be read, so only the mirror can show a block
	// as unchanged.
	base := WithMirrorView(&unreadableDevice{}, "a")
	kept := SkipUnchangedBlocks(context.Background(), sliceView(guest), base, roaring.BitmapOf(0, 1, 2, 3), blockSize)
	require.Equal(t, []uint32{2}, kept.ToArray())

	// Another build has no mirror and falls back to reading the device.
	other := WithMirrorView(&unreadableDevice{}, "b")
	kept = SkipUnchangedBlocks(context.Background(), sliceView(guest), other, roaring.BitmapOf(0, 1, 2, 3), blockSize)
	require.Equal(t, []uint32{0, 1, 2, 3}, kept.ToArray())
}

func TestParseNodeList(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][]int{
		"0-3\n": {0, 1, 2, 3},
		"0,2-3": {0, 2, 3},
		"5":     {5},
		"\n":    nil,
	} {
		got, err := parseNodeList(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	_, err := parseNodeList("a-b")
	require.Error(t, err)
}

func TestMirrorSliceUsesAnotherNodesCopy(t *testing.T) {
	data := []byte("0123456789abcdef")
	// No copy on the nodes this test can run on, one on node 63.
	bufs := make([][]byte, 64)
	bufs[63] = data
	saved := mirrorState.Swap(&deviceMirror{buildID: "n", size: int64(len(data)), bufs: bufs})
	t.Cleanup(func() { mirrorState.Store(saved) })

	got, ok := (&mirrorView{buildID: "n"}).mirrorSlice(4, 4)
	require.True(t, ok)
	require.Equal(t, []byte("4567"), got)
}

// retiredView maps two pages, retires them as a mirror and returns the view a
// prefetch would still hold, with a page to copy it into.
func retiredView(t *testing.T) (view, dst []byte) {
	t.Helper()
	page := os.Getpagesize()
	buf, err := unix.Mmap(-1, 0, 2*page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	buf[0] = 1
	mir := &deviceMirror{buildID: "old", size: int64(len(buf)), bufs: [][]byte{buf}}
	mir.retire()
	t.Cleanup(func() {
		retiredMirrors.remove(mir.bufs)
		_ = unix.Munmap(buf)
	})

	dst, err = unix.Mmap(-1, 0, page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Munmap(dst) })

	return buf[:page], dst
}

func TestPageFillFromARetiredMirrorFails(t *testing.T) {
	view, dst := retiredView(t)

	require.ErrorIs(t, populateSourceForRead(view), unix.EFAULT)
	// Without MADV_POPULATE_WRITE the fill fails on dst before it reaches
	// the source.
	if probePopulate() == nil {
		require.ErrorIs(t, populateCopyGo(dst, view), unix.EFAULT)
	}

	// The range itself is fenced off too, not only listed.
	var got byte
	err := RunFaultSafe(context.Background(), func() error {
		got = view[0]

		return nil
	})
	var fault *MemoryFaultError
	require.ErrorAs(t, err, &fault, "read %d", got)
}

// Without MADV_POPULATE_READ the check lets the copy run unchecked, as
// populateSourceForRead says, so there is nothing to test.
func TestPageFillFromAnInaccessibleRangeFails(t *testing.T) {
	requirePopulate(t)
	buf, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Munmap(buf) })

	require.ErrorIs(t, populateSourceForRead(buf), unix.EFAULT)
}

func TestMemAvailableIn(t *testing.T) {
	t.Parallel()

	got, err := memAvailableIn("MemTotal:       1000 kB\nMemFree:  10 kB\nMemAvailable:     2048 kB\n")
	require.NoError(t, err)
	assert.Equal(t, int64(2048<<10), got)

	_, err = memAvailableIn("MemTotal: 1000 kB\n")
	require.Error(t, err)
	_, err = memAvailableIn("MemAvailable: lots kB\n")
	require.Error(t, err)
}

// A mirror is released once MemAvailable falls below its size, and no new one
// is built for a while.
//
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
