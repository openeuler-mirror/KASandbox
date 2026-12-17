//go:build linux

package userfaultfd

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

type fakeBaseResource struct {
	copies atomic.Int32
	closed atomic.Bool
}

func (f *fakeBaseResource) fd() int { return 42 }
func (f *fakeBaseResource) copyPage(_ int64, _ []byte) error {
	f.copies.Add(1)
	return nil
}
func (f *fakeBaseResource) close() error {
	f.closed.Store(true)
	return nil
}

type fakePageReader struct {
	reads atomic.Int32
	fn    func(p []byte, off int64) (int, error)
}

func (r *fakePageReader) ReadAt(_ context.Context, p []byte, off int64) (int, error) {
	r.reads.Add(1)
	return r.fn(p, off)
}

func TestBaseLeaseEnsurePageFastPath(t *testing.T) {
	res := &fakeBaseResource{}
	store := &BaseStore{
		entries: make(map[string]*baseEntry),
		create:  func(int64, int64) (baseResource, error) { return res, nil },
	}

	const pageSize = header.PageSize
	lease1, err := store.Acquire("build-1", 4*pageSize, pageSize)
	require.NoError(t, err)
	lease2, err := store.Acquire("build-1", 4*pageSize, pageSize)
	require.NoError(t, err)

	var failFirst atomic.Bool
	failFirst.Store(true)
	src := &fakePageReader{
		fn: func(p []byte, off int64) (int, error) {
			if off == 2*pageSize && failFirst.Swap(false) {
				return 0, errors.New("transient read error")
			}
			clear(p)
			if off != pageSize {
				p[0] = byte(off/pageSize + 1)
			}
			return len(p), nil
		},
	}

	// Concurrent callers load data page 0 and zero page 1 once each, then hit fast path.
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 8 {
				z, err := lease1.EnsurePage(context.Background(), 0, src)
				assert.NoError(t, err)
				assert.False(t, z)

				z, err = lease2.EnsurePage(context.Background(), pageSize, src)
				assert.NoError(t, err)
				assert.True(t, z)
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(2), src.reads.Load())
	assert.Equal(t, int32(1), res.copies.Load(), "zero page should not be copied into memfd")

	// Failed fill is not cached; retry succeeds.
	_, err = lease1.EnsurePage(context.Background(), 2*pageSize, src)
	require.Error(t, err)
	z, err := lease2.EnsurePage(context.Background(), 2*pageSize, src)
	require.NoError(t, err)
	assert.False(t, z)
	assert.Equal(t, int32(2), res.copies.Load())

	// Release waits for ops and closes resource only on last lease.
	require.NoError(t, lease1.Release())
	assert.False(t, res.closed.Load())
	_, err = lease1.EnsurePage(context.Background(), 0, src)
	assert.ErrorIs(t, err, ErrBaseLeaseReleased)

	require.NoError(t, lease2.Release())
	assert.True(t, res.closed.Load())
}
