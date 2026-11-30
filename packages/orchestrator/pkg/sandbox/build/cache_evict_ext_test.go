package build

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

// With E2B_FS_STORE_LINK the disk-pressure eviction passes over a diff whose
// cache file is linked from the storage, as deleting it frees nothing, and
// schedules the next one instead; once the link is gone the diff is evictable
// again.
//
//nolint:paralleltest // replaces the package's storeLinkedDiffs
func TestDiskEvictionSkipsALinkedDiff(t *testing.T) {
	saved := storeLinkedDiffs
	storeLinkedDiffs = true
	t.Cleanup(func() { storeLinkedDiffs = saved })

	cachePath := t.TempDir()
	c, err := cfg.Parse()
	require.NoError(t, err)
	store, err := NewDiffStore(c, flagsWithMaxBuildCachePercentage(t, 100), cachePath, time.Hour, time.Hour)
	require.NoError(t, err)

	linked := newRootFSDiff(t, cachePath, "build-linked")
	store.Add(linked)
	plain := newRootFSDiff(t, cachePath, "build-plain")
	store.Add(plain)

	path, err := linked.CachePath(t.Context())
	require.NoError(t, err)
	size, err := linked.FileSize(t.Context())
	require.NoError(t, err)
	require.Positive(t, size)
	stored := path + ".stored"
	require.NoError(t, os.Link(path, stored))
	size, err = linked.FileSize(t.Context())
	require.NoError(t, err)
	require.Zero(t, size, "deleting a linked cache file frees nothing")

	ok, err := store.deleteOldestFromCache(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, store.isBeingDeleted(linked.CacheKey()), "the oldest frees nothing and is passed over")
	require.True(t, store.isBeingDeleted(plain.CacheKey()))

	require.NoError(t, os.Remove(stored))
	ok, err = store.deleteOldestFromCache(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, store.isBeingDeleted(linked.CacheKey()), "without the link it is evictable again")
}

// exportingSource is the cache of a diff whose background memory export still
// runs: asked its size, it would wait for the export, here forever.
type exportingSource struct {
	block.DiffSource
}

func (*exportingSource) Ready() bool { return false }

func (*exportingSource) FileSize(ctx context.Context) (int64, error) {
	<-ctx.Done()

	return 0, ctx.Err()
}

// The disk-pressure eviction neither waits for a running export nor takes a
// diff a snapshot upload still reads; it schedules the next one instead.
func TestDiskEvictionSkipsRunningExportsAndUploads(t *testing.T) {
	cachePath := t.TempDir()
	c, err := cfg.Parse()
	require.NoError(t, err)
	store, err := NewDiffStore(c, flagsWithMaxBuildCachePercentage(t, 100), cachePath, time.Hour, time.Hour)
	require.NoError(t, err)

	exporting := &localDiff{cacheKey: GetDiffStoreKey("build-exporting", Memfile), cache: &exportingSource{}}
	store.Add(exporting)
	uploading := newRootFSDiff(t, cachePath, "build-uploading")
	store.Add(uploading)
	plain := newRootFSDiff(t, cachePath, "build-plain")
	store.Add(plain)
	unpin := PinUploads(uploading.CacheKey())

	done := make(chan struct{})
	go func() {
		defer close(done)
		ok, err := store.deleteOldestFromCache(t.Context())
		assert.NoError(t, err)
		assert.True(t, ok)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the eviction waited for a running export")
	}
	require.False(t, store.isBeingDeleted(exporting.CacheKey()))
	require.False(t, store.isBeingDeleted(uploading.CacheKey()), "an upload still reads it")
	require.True(t, store.isBeingDeleted(plain.CacheKey()))

	unpin()
	unpin()
	require.False(t, uploadPinned(uploading.CacheKey()), "unpinned once")
}

// A delete scheduled before an upload pinned the diff does not go ahead.
func TestScheduledDeleteSparesAnUploadPinnedDiff(t *testing.T) {
	cachePath := t.TempDir()
	c, err := cfg.Parse()
	require.NoError(t, err)
	store, err := NewDiffStore(c, flagsWithMaxBuildCachePercentage(t, 100), cachePath, time.Hour, 50*time.Millisecond)
	require.NoError(t, err)

	diff := newRootFSDiff(t, cachePath, "build-late-pin")
	store.Add(diff)
	store.scheduleDelete(t.Context(), diff.CacheKey(), 1024)
	unpin := PinUploads(diff.CacheKey(), diff.CacheKey())
	defer unpin()

	time.Sleep(300 * time.Millisecond)
	require.True(t, store.Has(diff), "kept while the upload reads it")
	require.False(t, store.isBeingDeleted(diff.CacheKey()), "eligible again once unpinned")
}
