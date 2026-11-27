package storage

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Closing the last entry of a build removes the build's directories; closing
// another entry first leaves the remaining entry's files alone.
func TestCachePathsCloseRemovesTheBuildWithItsLastEntry(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	config := Config{TemplateCacheDir: root}

	first, err := Paths{BuildID: "build"}.Cache(config)
	require.NoError(t, err)
	second, err := Paths{BuildID: "build"}.Cache(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(first.CacheMetadata(), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(second.CacheSnapfile(), []byte("snap"), 0o600))

	require.NoError(t, first.Close())
	assert.NoFileExists(t, first.CacheMetadata())
	assert.FileExists(t, second.CacheSnapfile(), "another entry of the build must stay")

	require.NoError(t, second.Close())
	assert.NoDirExists(t, filepath.Join(root, "build"))
	assert.DirExists(t, root)

	// Closing again is harmless.
	require.NoError(t, second.Close())
}

// Without a build ID the entry's directory is directly under the cache root,
// which Close must never remove.
func TestCachePathsCloseKeepsTheCacheRoot(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	p, err := Paths{}.Cache(Config{TemplateCacheDir: root})
	require.NoError(t, err)
	require.NoError(t, p.Close())
	assert.DirExists(t, root)
}

// Entries of one build are created and closed at once, so a Close may remove
// the build's directories while a Cache is creating them. Cache must not fail,
// and the build's directories go with the last entry.
func TestCachePathsCacheAndCloseOfOneBuildAtOnce(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	config := Config{TemplateCacheDir: root}

	const workers, rounds = 8, 1000

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range rounds {
				p, err := Paths{BuildID: "build"}.Cache(config)
				if !assert.NoError(t, err) {
					return
				}
				if !assert.NoError(t, os.WriteFile(p.CacheMetadata(), nil, 0o600)) {
					return
				}
				if !assert.NoError(t, p.Close()) {
					return
				}
			}
		})
	}
	wg.Wait()

	assert.NoDirExists(t, filepath.Join(root, "build"))
}
