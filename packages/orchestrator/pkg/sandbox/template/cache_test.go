//go:build linux

package template

import (
	"context"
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

func newTestCache(defaultTTL time.Duration) *Cache {
	return &Cache{
		cache: ttlcache.New(ttlcache.WithTTL[string, Template](defaultTTL)),
	}
}

// simulateGetTemplate mimics getTemplateWithFetch's lock-protected TTL logic
// without needing a full storageTemplate (which requires disk paths).
func simulateGetTemplate(c *Cache, key string, maxSandboxLengthHours int64) {
	ttl := templateExpiration
	if maxSandboxLengthHours > 0 {
		ttl = max(ttl, time.Duration(maxSandboxLengthHours)*time.Hour+templateExpirationBuffer)
	}

	c.extendMu.Lock()
	t, found := c.cache.GetOrSet(key, nil, ttlcache.WithTTL[string, Template](ttl))
	if found && t.TTL() < ttl {
		c.cache.Set(key, t.Value(), ttl)
	}
	c.extendMu.Unlock()
}

func TestGetTemplate_ExtendsTTL(t *testing.T) {
	t.Parallel()

	defaultTTL := 50 * time.Millisecond
	c := newTestCache(defaultTTL)
	go c.cache.Start()
	defer c.cache.Stop()

	key := "build-long-running"
	c.cache.Set(key, nil, defaultTTL)

	simulateGetTemplate(c, key, 168)

	item := c.cache.Get(key)
	require.NotNil(t, item)
	assert.Equal(t, 168*time.Hour+templateExpirationBuffer, item.TTL())

	time.Sleep(defaultTTL + 20*time.Millisecond)

	item = c.cache.Get(key)
	assert.NotNil(t, item, "entry must survive past the original default TTL")
}

func TestGetTemplate_NeverShortens(t *testing.T) {
	t.Parallel()

	c := newTestCache(time.Hour)
	key := "build-shared"

	simulateGetTemplate(c, key, 168)

	item := c.cache.Get(key)
	require.NotNil(t, item)
	longTTL := item.TTL()

	simulateGetTemplate(c, key, 24)

	item = c.cache.Get(key)
	require.NotNil(t, item)
	assert.Equal(t, longTTL, item.TTL(), "TTL must not decrease when a shorter team accesses the template")
}

func TestGetTemplate_DefaultTTLForZero(t *testing.T) {
	t.Parallel()

	c := newTestCache(time.Hour)
	key := "build-default"

	simulateGetTemplate(c, key, 0)

	item := c.cache.Get(key)
	require.NotNil(t, item)
	assert.Equal(t, templateExpiration, item.TTL())
}

func TestGetTemplate_SetDoesNotTriggerOnEviction(t *testing.T) {
	t.Parallel()

	inner := ttlcache.New(ttlcache.WithTTL[string, Template](time.Hour))

	evicted := false
	inner.OnEviction(func(_ context.Context, _ ttlcache.EvictionReason, _ *ttlcache.Item[string, Template]) {
		evicted = true
	})

	c := &Cache{cache: inner}

	key := "build-1"
	c.cache.Set(key, nil, ttlcache.DefaultTTL)
	simulateGetTemplate(c, key, 168)

	assert.False(t, evicted, "Set() on existing key must NOT trigger OnEviction")

	item := c.cache.Get(key)
	require.NotNil(t, item)
	assert.Equal(t, 168*time.Hour+templateExpirationBuffer, item.TTL())
}

func TestWithoutExtend_EntryEvictedEarly(t *testing.T) {
	t.Parallel()

	defaultTTL := 50 * time.Millisecond
	c := newTestCache(defaultTTL)
	go c.cache.Start()
	defer c.cache.Stop()

	key := "build-will-expire"
	c.cache.Set(key, nil, defaultTTL)

	time.Sleep(defaultTTL + 30*time.Millisecond)

	item := c.cache.Get(key)
	assert.Nil(t, item, "without TTL extension, the entry should be evicted after the default TTL")
}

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

func TestGetTemplate_CacheHitSkipsStorageFlags(t *testing.T) {
	t.Parallel()

	c := newTestCache(time.Hour)
	buildID := "cached-build"
	expected := &storageTemplate{}
	c.cache.Set(storage.Paths{BuildID: buildID}.CacheKey(), expected, time.Hour)

	// c.flags is nil; reaching useNFSCache or PeerToPeerChunkTransferFlag on a cache hit would panic.
	got, err := c.GetTemplate(t.Context(), buildID, false, false)
	require.NoError(t, err)
	assert.Same(t, expected, got)
}
