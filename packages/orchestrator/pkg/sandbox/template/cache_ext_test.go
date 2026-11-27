//go:build linux

package template

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jellydator/ttlcache/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/build"
	buildmocks "github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/build/mocks"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// A snapshot the cache fails to take stays with the caller, who closes it: none
// of its diffs may be left in the diff store, whose eviction would close them a
// second time. The provisional swap is still signalled.
func TestAddSnapshot_FailureLeavesTheDiffsToTheCaller(t *testing.T) {
	t.Parallel()

	// A file where the template cache directory should be fails the template.
	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, nil, 0o644))

	store, err := build.NewDiffStore(cfg.Config{}, nil, t.TempDir(), time.Hour, time.Hour)
	require.NoError(t, err)

	c := &Cache{
		config: cfg.Config{BuilderConfig: cfg.BuilderConfig{
			StorageConfig: storage.Config{TemplateCacheDir: notADir},
		}},
		cache:      ttlcache.New(ttlcache.WithTTL[string, Template](time.Hour)),
		buildStore: store,
	}

	buildID := uuid.NewString()
	diff := func(key build.DiffStoreKey) *buildmocks.MockDiff {
		d := buildmocks.NewMockDiff(t)
		d.EXPECT().CacheKey().Return(key).Maybe()

		return d
	}
	memfileKey := build.GetDiffStoreKey(buildID, build.Memfile)
	rootfsKey := build.GetDiffStoreKey(buildID, build.Rootfs)
	provisionalKey := build.GetDiffStoreKey(uuid.NewString(), build.Memfile)

	swapped := false
	err = c.AddSnapshot(t.Context(), buildID,
		utils.NewSetOnce[*header.Header](), resolvedHeader(mustHeader(t, uuid.New())),
		nil, nil, nil,
		diff(memfileKey), diff(rootfsKey),
		mustHeader(t, uuid.New()), diff(provisionalKey),
		time.Now(),
		func() { swapped = true },
	)
	require.Error(t, err)

	for _, key := range []build.DiffStoreKey{memfileKey, rootfsKey, provisionalKey} {
		_, found := store.Lookup(key)
		assert.False(t, found, "diff %s must not be in the store", key)
	}
	assert.True(t, swapped, "the provisional swap must be signalled on failure")
}
