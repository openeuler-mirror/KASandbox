//go:build linux

package block

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// gatedDevice is a base device whose first read signals entered and then
// waits for release, so a test can act in the middle of an Overlay read.
type gatedDevice struct {
	*fakeOriginalDevice

	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (g *gatedDevice) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	first := false
	g.once.Do(func() { first = true })
	if first {
		close(g.entered)
		<-g.release
	}

	return g.fakeOriginalDevice.ReadAt(ctx, p, off)
}

// TestOverlayReadAt_WritableCacheSwappedAndClosedMidRead covers a read that
// loaded the writable cache before a SwapCache, while the background fold then
// copied that cache into the new one and closed it: the read must take the
// block from the new writable cache instead of failing on the closed one.
func TestOverlayReadAt_WritableCacheSwappedAndClosedMidRead(t *testing.T) {
	t.Parallel()

	blockSize := int64(header.PageSize)
	base := &gatedDevice{
		fakeOriginalDevice: &fakeOriginalDevice{data: fill(2*blockSize, 0xCC)},
		entered:            make(chan struct{}),
		release:            make(chan struct{}),
	}

	c0, err := NewCache(2*blockSize, blockSize, t.TempDir()+"/c0", false)
	require.NoError(t, err)
	o := NewOverlay(base, c0)

	// Block 1 is dirty in c0; block 0 resolves through the base device.
	_, err = o.WriteAt(fill(blockSize, 0xAA), blockSize)
	require.NoError(t, err)

	type result struct {
		buf []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		buf := make([]byte, 2*blockSize)
		_, rerr := o.ReadAt(context.Background(), buf, 0)
		done <- result{buf, rerr}
	}()

	// The read holds c0 and waits on the base device for block 0.
	<-base.entered

	c1, err := NewCache(2*blockSize, blockSize, t.TempDir()+"/c1", false)
	require.NoError(t, err)
	_, err = o.SwapCache(c1)
	require.NoError(t, err)
	detached, err := o.FoldSealing()
	require.NoError(t, err)
	require.Same(t, c0, detached)
	require.NoError(t, detached.Close())

	close(base.release)
	r := <-done
	require.NoError(t, r.err)
	require.Equal(t, fill(blockSize, 0xCC), r.buf[:blockSize], "block 0 from the base device")
	require.Equal(t, fill(blockSize, 0xAA), r.buf[blockSize:], "block 1 from the folded writable cache")

	require.NoError(t, o.Close())
}
