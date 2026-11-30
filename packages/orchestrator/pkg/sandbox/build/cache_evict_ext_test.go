package build

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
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
