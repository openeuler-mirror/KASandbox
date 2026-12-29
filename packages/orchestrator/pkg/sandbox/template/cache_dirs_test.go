//go:build linux

package template

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jellydator/ttlcache/v3"
	"github.com/launchdarkly/go-server-sdk/v7/testhelpers/ldtestdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	blockmetrics "github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block/metrics"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/build"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/template/peerclient"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/template/metadata"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func TestEvictionRemovesTheTemplateCacheDirectories(t *testing.T) {
	t.Parallel()
	c, config := newDirsTestCache(t)
	root := config.StorageConfig.TemplateCacheDir
	loaded := uuid.NewString()
	tmpl := cachedTemplate(t, c, config, loaded, time.Hour)
	require.NoError(t, tmpl.snapfile.SetValue(&storageFile{path: writeFile(t, tmpl.paths.CacheSnapfile())}))
	require.NoError(t, tmpl.metafile.SetValue(&storageFile{path: writeFile(t, tmpl.paths.CacheMetadata())}))
	paused := uuid.NewString()
	files, err := storage.Paths{BuildID: paused}.Cache(config.StorageConfig)
	require.NoError(t, err)
	snapfile := writeFile(t, files.CacheSnapfile())
	metafile := writeFile(t, files.CacheMetadata())
	err = c.AddSnapshot(t.Context(), paused, failedHeader(), failedHeader(),
		NewLocalFileLink(snapfile), NewLocalFileLink(metafile), &files,
		&build.NoDiff{}, &build.NoDiff{}, nil, nil, time.Time{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{files.CacheIdentifier}, entries(t, filepath.Join(root, paused, "cache")),
		"the snapshot is cached in the pause's directory")
	for _, buildID := range []string{loaded, paused} {
		got, err := c.GetTemplate(t.Context(), buildID, true, false)
		require.NoError(t, err)
		assert.Equal(t, buildID, got.Files().BuildID)
		assert.Len(t, entries(t, filepath.Join(root, buildID, "cache")), 1, "a create from a cached template leaves no directory")
	}
	c.Invalidate(loaded)
	assert.Eventually(t, func() bool { return !exists(filepath.Join(root, loaded)) }, 10*time.Second, 10*time.Millisecond,
		"the evicted template's build directory is left")
	assert.FileExists(t, snapfile, "a cached template keeps its snapfile")
	assert.FileExists(t, metafile, "a cached template keeps its metadata")
	c.Invalidate(paused)
	assert.Eventually(t, func() bool { return !exists(filepath.Join(root, paused)) }, 10*time.Second, 10*time.Millisecond,
		"the evicted snapshot's build directory is left")
	assert.Empty(t, entries(t, root))
}

func TestGetTemplateOfACachedBuild(t *testing.T) {
	t.Parallel()
	c, config := newDirsTestCache(t)
	buildID := uuid.NewString()
	tmpl := cachedTemplate(t, c, config, buildID, time.Hour)
	cacheDir := filepath.Join(config.StorageConfig.TemplateCacheDir, buildID, "cache")
	// Without root a creation in this directory fails; as root the entries checked below show it.
	require.NoError(t, os.Chmod(cacheDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(cacheDir, 0o700) })
	get := func(opts ...GetTemplateOpts) *ttlcache.Item[string, Template] {
		got, err := c.GetTemplate(t.Context(), buildID, false, false, opts...)
		require.NoError(t, err, "a create from a cached template creates a directory")
		assert.Same(t, tmpl, got)
		item := c.Items()[buildID]
		require.NotNil(t, item)

		return item
	}
	assert.Equal(t, templateExpiration, get().TTL(), "a shorter TTL is extended to the default")
	item := get(GetTemplateOpts{MaxSandboxLengthHours: 48})
	assert.Equal(t, 48*time.Hour+templateExpirationBuffer, item.TTL(), "the TTL is extended to the sandbox's maximum length")
	expiresAt := item.ExpiresAt()
	time.Sleep(10 * time.Millisecond)
	item = get()
	assert.Equal(t, 48*time.Hour+templateExpirationBuffer, item.TTL(), "a longer TTL is never shortened")
	assert.True(t, item.ExpiresAt().After(expiresAt), "the entry is touched")
	assert.Equal(t, []string{tmpl.Files().CacheIdentifier}, entries(t, cacheDir))
}

// TestDropFailedLoadsAgain: a template that could not be loaded completely stays failed in the cache until a start that
// failed from it drops it.
func TestDropFailedLoadsAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		away  string
		check func(*testing.T, *storageTemplate) bool
	}{
		"object missing": {storage.SnapfileName, func(_ *testing.T, tmpl *storageTemplate) bool {
			_, err := tmpl.Snapfile()

			return err == nil
		}},
		"header missing, taken for a v1 template": {storage.MemfileName + storage.HeaderSuffix, func(t *testing.T, tmpl *storageTemplate) bool {
			t.Helper()
			memfile, err := tmpl.Memfile(t.Context())
			require.NoError(t, err)
			size, err := memfile.Size(t.Context())
			require.NoError(t, err)

			return size == 4*header.HugepageSize
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _ := newDirsTestCache(t)
			buildID := uuid.New()
			dir := t.TempDir()
			provider, err := storage.NewProvider(t.Context(), storage.Spec{Provider: storage.LocalStorageProvider, BasePath: dir})
			require.NoError(t, err)
			c.persistence = provider
			objects := filepath.Join(dir, buildID.String())
			require.NoError(t, os.MkdirAll(objects, 0o755))
			for _, o := range []struct {
				name string
				size uint64
				page uint64
			}{{storage.MemfileName, 4 * header.HugepageSize, header.HugepageSize}, {storage.RootfsName, 8 * header.PageSize, header.PageSize}} {
				h, err := header.NewHeader(&header.Metadata{Version: 3, BuildId: buildID, BaseBuildId: buildID, Size: o.size, BlockSize: o.page, Generation: 1}, nil)
				require.NoError(t, err)
				b, err := header.SerializeHeader(h)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(objects, o.name+storage.HeaderSuffix), b, 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(objects, o.name), make([]byte, o.page), 0o644))
			}
			writeFile(t, filepath.Join(objects, storage.SnapfileName))
			require.NoError(t, metadata.V1TemplateVersion().ToFile(filepath.Join(objects, storage.MetadataName)))
			away := filepath.Join(objects, tc.away)
			require.NoError(t, os.Rename(away, away+".away"))

			get := func() *storageTemplate {
				got, err := c.GetTemplate(t.Context(), buildID.String(), true, false)
				require.NoError(t, err)
				tmpl := got.(*storageTemplate)
				_, _ = tmpl.memfile.Wait()
				_, _ = tmpl.rootfs.Wait()
				_, _ = tmpl.snapfile.Wait()
				_, _ = tmpl.metafile.Wait()

				return tmpl
			}
			failed := get()
			require.False(t, tc.check(t, failed))
			require.NoError(t, os.Rename(away+".away", away))
			assert.Same(t, failed, get(), "the failed template stays cached")
			c.DropFailed(t.Context(), buildID.String(), failed)
			loaded := get()
			assert.NotSame(t, failed, loaded)
			assert.True(t, tc.check(t, loaded), "loading again finds the object")
			c.DropFailed(t.Context(), buildID.String(), loaded)
			assert.Same(t, loaded, get(), "a completely loaded template is kept")
			c.DropFailed(t.Context(), buildID.String(), failed)
			assert.Same(t, loaded, get(), "a late failure of the dropped template leaves the new one")
		})
	}
}

func newDirsTestCache(t *testing.T) (*Cache, cfg.Config) {
	t.Helper()
	ff, err := featureflags.NewClientWithDatasource(ldtestdata.DataSource())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ff.Close(t.Context()) })
	var config cfg.Config
	config.DefaultCacheDir = t.TempDir()
	config.StorageConfig = storage.Config{TemplateCacheDir: t.TempDir()}
	c, err := NewCache(config, ff, nil, blockmetrics.Metrics{}, peerclient.NopResolver())
	require.NoError(t, err)

	return c, config
}

func cachedTemplate(t *testing.T, c *Cache, config cfg.Config, buildID string, ttl time.Duration) *storageTemplate {
	t.Helper()
	tmpl, err := newTemplateFromStorage(config.BuilderConfig, buildID, failedHeader(), failedHeader(),
		nil, blockmetrics.Metrics{}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.NoError(t, tmpl.memfile.SetError(errors.New("no memfile")))
	require.NoError(t, tmpl.rootfs.SetError(errors.New("no rootfs")))
	c.cache.Set(tmpl.Files().CacheKey(), tmpl, ttl)

	return tmpl
}

func failedHeader() *utils.SetOnce[*header.Header] {
	h := utils.NewSetOnce[*header.Header]()
	_ = h.SetError(errors.New("no header"))

	return h
}

func writeFile(t *testing.T, path string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))

	return path
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(list))
	for _, e := range list {
		names = append(names, e.Name())
	}

	return names
}

func exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}
