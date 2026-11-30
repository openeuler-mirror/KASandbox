//go:build linux

package template

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/launchdarkly/go-server-sdk/v7/testhelpers/ldtestdata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	blockmetrics "github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block/metrics"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/build"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/template/peerclient"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// Evicting a cached template removes its files and its cache directory, and
// with the last entry of a build the build's directories, without touching
// the files of a template still cached. A snapshot added by a pause is cached
// in the pause's directory, and a create that finds the template cached
// leaves no directory behind.
func TestEvictionRemovesTheTemplateCacheDirectories(t *testing.T) {
	t.Parallel()

	c, config := newDirsTestCache(t)
	root := config.StorageConfig.TemplateCacheDir

	// A template loaded from storage, with its snapfile and metadata in its
	// own cache directory.
	loaded := uuid.NewString()
	tmpl := cachedTemplate(t, c, config, loaded, time.Hour)
	require.NoError(t, tmpl.snapfile.SetValue(&storageFile{path: writeFile(t, tmpl.paths.CacheSnapfile())}))
	require.NoError(t, tmpl.metafile.SetValue(&storageFile{path: writeFile(t, tmpl.paths.CacheMetadata())}))

	// A snapshot added by a pause, with its snapfile and metadata in the
	// pause's cache directory.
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

	// Creates from the cached templates.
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

// A create from a cached template finds it before creating a new template
// and a cache directory for it, so it succeeds where no directory can be
// created and leaves the build's directory as it was.
func TestGetTemplateOfACachedBuildCreatesNoDirectory(t *testing.T) {
	t.Parallel()

	c, config := newDirsTestCache(t)
	buildID := uuid.NewString()
	tmpl := cachedTemplate(t, c, config, buildID, templateExpiration)

	cacheDir := filepath.Join(config.StorageConfig.TemplateCacheDir, buildID, "cache")
	// Without root a directory that cannot be written makes a creation fail
	// loudly; root ignores the mode, and the entries checked below still show
	// a directory that was created.
	require.NoError(t, os.Chmod(cacheDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(cacheDir, 0o700) })

	for range 3 {
		got, err := c.GetTemplate(t.Context(), buildID, false, false)
		require.NoError(t, err, "a create from a cached template creates a directory")
		assert.Same(t, tmpl, got)
	}
	assert.Equal(t, []string{tmpl.Files().CacheIdentifier}, entries(t, cacheDir))
}

// A create from a cached template touches the entry and extends its TTL to
// the sandbox's maximum length, as one that adds the template does.
func TestGetTemplateOfACachedBuildExtendsItsTTL(t *testing.T) {
	t.Parallel()

	c, config := newDirsTestCache(t)
	buildID := uuid.NewString()
	tmpl := cachedTemplate(t, c, config, buildID, time.Hour)

	got, err := c.GetTemplate(t.Context(), buildID, false, false)
	require.NoError(t, err)
	assert.Same(t, tmpl, got)
	item := c.Items()[buildID]
	require.NotNil(t, item)
	assert.Equal(t, templateExpiration, item.TTL(), "a shorter TTL is extended to the default")

	got, err = c.GetTemplate(t.Context(), buildID, false, false, GetTemplateOpts{MaxSandboxLengthHours: 48})
	require.NoError(t, err)
	assert.Same(t, tmpl, got)
	item = c.Items()[buildID]
	require.NotNil(t, item)
	assert.Equal(t, 48*time.Hour+templateExpirationBuffer, item.TTL(), "the TTL is extended to the sandbox's maximum length")

	expiresAt := item.ExpiresAt()
	time.Sleep(10 * time.Millisecond)
	got, err = c.GetTemplate(t.Context(), buildID, false, false)
	require.NoError(t, err)
	assert.Same(t, tmpl, got)
	item = c.Items()[buildID]
	require.NotNil(t, item)
	assert.Equal(t, 48*time.Hour+templateExpirationBuffer, item.TTL(), "a longer TTL is never shortened")
	assert.True(t, item.ExpiresAt().After(expiresAt), "the entry is touched")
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

// cachedTemplate caches a template of buildID, whose memfile and rootfs
// failed, with the given TTL.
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
