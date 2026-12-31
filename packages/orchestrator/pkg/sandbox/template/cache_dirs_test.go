//go:build linux

package template

import (
	"context"
	"errors"
	"fmt"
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

// storedBuild writes the objects of a build of 4 huge pages and 8 disk blocks, of which it holds one each, and returns its
// ID, its directory and a function that loads its template from the cache.
func storedBuild(t *testing.T, c *Cache) (string, string, func() *storageTemplate) {
	t.Helper()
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

	return buildID.String(), objects, func() *storageTemplate {
		got, err := c.GetTemplate(t.Context(), buildID.String(), true, false)
		require.NoError(t, err)
		tmpl := got.(*storageTemplate)
		_, _ = tmpl.memfile.Wait()
		_, _ = tmpl.rootfs.Wait()
		_, _ = tmpl.snapfile.Wait()
		_, _ = tmpl.metafile.Wait()

		return tmpl
	}
}

// TestDropFailedLoadsAgain: a template that could not be loaded completely stays failed in the cache until a start that
// failed from it drops it.
func TestDropFailedLoadsAgain(t *testing.T) {
	t.Parallel()
	for _, away := range []string{storage.SnapfileName, storage.MemfileName + storage.HeaderSuffix, storage.RootfsName + storage.HeaderSuffix} {
		t.Run(away, func(t *testing.T) {
			t.Parallel()
			c, _ := newDirsTestCache(t)
			buildID, objects, get := storedBuild(t, c)
			loadErr := func(tmpl *storageTemplate) error {
				_, snapfileErr := tmpl.snapfile.Result()
				_, memfileErr := tmpl.memfile.Result()
				_, rootfsErr := tmpl.rootfs.Result()

				return errors.Join(snapfileErr, memfileErr, rootfsErr)
			}
			path := filepath.Join(objects, away)
			require.NoError(t, os.Rename(path, path+".away"))
			failed := get()
			require.ErrorIs(t, loadErr(failed), storage.ErrObjectNotExist, "the object is not made up for")
			require.NoError(t, os.Rename(path+".away", path))
			assert.Same(t, failed, get(), "the failed template stays cached")
			c.DropFailed(t.Context(), buildID, failed, fmt.Errorf("init envd: %w", context.Canceled))
			assert.Same(t, failed, get(), "a start that failed for another reason keeps the template")
			startErr := fmt.Errorf("failed to resume: %w", loadErr(failed))
			c.DropFailed(t.Context(), buildID, failed, startErr)
			loaded := get()
			assert.NotSame(t, failed, loaded)
			require.NoError(t, loadErr(loaded), "loading again finds the object")
			c.DropFailed(t.Context(), buildID, loaded, startErr)
			assert.Same(t, loaded, get(), "a completely loaded template is kept")
			c.DropFailed(t.Context(), buildID, failed, startErr)
			assert.Same(t, loaded, get(), "a late failure of the dropped template leaves the new one")
		})
	}
}

// TestDropFailedKeepsTheFiles: sandboxes that run from a dropped template read its files when they are paused, so the files
// stay for as long as the cache would have kept them.
func TestDropFailedKeepsTheFiles(t *testing.T) {
	t.Parallel()
	c, _ := newDirsTestCache(t)
	buildID, objects, get := storedBuild(t, c)
	require.NoError(t, os.Remove(filepath.Join(objects, storage.SnapfileName)))
	used := get()
	_, startErr := used.Snapfile()
	require.Error(t, startErr)
	const left = 500 * time.Millisecond
	c.cache.Set(used.Files().CacheKey(), used, left)
	c.DropFailed(t.Context(), buildID, used, startErr)
	assert.NotSame(t, used, get())
	time.Sleep(left / 5) // the eviction handler runs in its own goroutine
	_, err := used.Metadata()
	require.NoError(t, err, "a sandbox that runs from the dropped template can no longer be paused")
	assert.Eventually(t, func() bool {
		_, err := os.Stat(used.Files().CacheMetadata())

		return os.IsNotExist(err)
	}, 10*time.Second, 10*time.Millisecond, "the files of the dropped template are left")
	_, err = get().Metadata()
	require.NoError(t, err, "closing the dropped template removed the files of the new one")
}

// TestDropFailedWithoutMetadata: a build without metadata is taken for a v1 template, which starts well. It is loaded again
// only if the metadata has been uploaded since.
func TestDropFailedWithoutMetadata(t *testing.T) {
	t.Parallel()
	c, _ := newDirsTestCache(t)
	buildID, objects, get := storedBuild(t, c)
	path := filepath.Join(objects, storage.MetadataName)
	require.NoError(t, os.Rename(path, path+".away"))
	tmpl := get()
	startErr := errors.New("envd did not answer")
	c.DropFailed(t.Context(), buildID, tmpl, startErr)
	assert.Same(t, tmpl, get(), "a template that has no metadata is kept")
	require.NoError(t, os.Rename(path+".away", path))
	c.DropFailed(t.Context(), buildID, tmpl, startErr)
	assert.NotSame(t, tmpl, get(), "the metadata uploaded since is not loaded")
}

// TestHeaderlessObjects: only a build with neither header and no metadata is a v1 template, whose objects are whole files.
// Any other build without a header was not uploaded completely, and its object holds a diff.
func TestHeaderlessObjects(t *testing.T) {
	t.Parallel()
	memfileHeader, rootfsHeader := storage.MemfileName+storage.HeaderSuffix, storage.RootfsName+storage.HeaderSuffix
	for name, tc := range map[string]struct {
		missing         []string
		memfile, rootfs bool
	}{
		"v1 template":                     {[]string{memfileHeader, rootfsHeader, storage.MetadataName}, true, true},
		"metadata but no header":          {[]string{memfileHeader, rootfsHeader}, false, false},
		"rootfs header, metadata missing": {[]string{rootfsHeader, storage.MetadataName}, true, false},
		"memory header, metadata missing": {[]string{memfileHeader, storage.MetadataName}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _ := newDirsTestCache(t)
			_, objects, get := storedBuild(t, c)
			for _, m := range tc.missing {
				require.NoError(t, os.Remove(filepath.Join(objects, m)))
			}
			tmpl := get()
			_, memfileErr := tmpl.memfile.Result()
			_, rootfsErr := tmpl.rootfs.Result()
			for _, r := range []struct {
				ok  bool
				err error
			}{{tc.memfile, memfileErr}, {tc.rootfs, rootfsErr}} {
				if r.ok {
					assert.NoError(t, r.err)
				} else {
					assert.ErrorIs(t, r.err, storage.ErrObjectNotExist)
				}
			}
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
