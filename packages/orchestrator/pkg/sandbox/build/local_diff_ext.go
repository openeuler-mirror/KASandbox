//go:build linux

package build

import (
	"os"
)

// E2B_CACHE_SKIP_FSYNC=1 stops fsyncing the diff files written to the
// node-local cache directory. These files are only used within this process:
// the orchestrator empties the cache directory at every start and the upload
// reads the same page cache, so fsync guarantees nothing, while at 100
// concurrent pauses hundreds of fsyncs queue on XFS log forces. With async the
// fsync runs in a background goroutine instead: it does not hold up pause and
// checkpoint, and dirty pages are still written back promptly instead of piling
// up until periodic writeback flushes them in a batch and throttles the exports
// and writes of that moment together.
var (
	cacheFsyncMode = os.Getenv("E2B_CACHE_SKIP_FSYNC")
	skipCacheFsync = cacheFsyncMode == "1" || cacheFsyncMode == "async"
)

// syncCacheFile fsyncs the diff file before it is handed out, unless
// E2B_CACHE_SKIP_FSYNC says otherwise.
func (f *LocalDiffFile) syncCacheFile() error {
	if !skipCacheFsync {
		return f.File.Sync()
	}
	if cacheFsyncMode == "async" {
		go func(path string) {
			if g, err := os.Open(path); err == nil {
				_ = g.Sync()
				_ = g.Close()
			}
		}(f.cachePath)
	}

	return nil
}
