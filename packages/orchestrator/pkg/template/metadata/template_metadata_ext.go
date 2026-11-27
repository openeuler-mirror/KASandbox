package metadata

import (
	"fmt"
	"os"

	"github.com/e2b-dev/infra/packages/shared/pkg/ioutils"
)

// E2B_CACHE_META_SKIP_FSYNC=1 stops fsyncing the snapshot metadata written to
// the node-local cache directory, or the directory on an atomic replace.
// These files live in a directory with a random name that each orchestrator
// process creates under the template cache and never reuses, so a file left
// truncated by a power loss is not read again; the directory is not cleaned at
// start either. Only keep the fsync skipped while that holds. At 100 concurrent
// pauses and checkpoints, hundreds of fsyncs queue on XFS log forces, each
// waiting hundreds of milliseconds to seconds while background writeback
// saturates the disk.
var skipCacheMetaFsync = os.Getenv("E2B_CACHE_META_SKIP_FSYNC") == "1"

// ToCacheFile writes the metadata into the node-local cache, honouring E2B_CACHE_META_SKIP_FSYNC.
func (t Template) ToCacheFile(path string) error {
	if !skipCacheMetaFsync {
		return t.ToFile(path)
	}

	mr, err := serialize(t)
	if err != nil {
		return err
	}

	if err := ioutils.WriteToFileFromReaderNoSync(path, mr); err != nil {
		return fmt.Errorf("failed to write metadata to file: %w", err)
	}

	return nil
}

// ReplaceCacheFile atomically replaces metadata in the node-local cache, honouring E2B_CACHE_META_SKIP_FSYNC.
func (t Template) ReplaceCacheFile(path string) error {
	if !skipCacheMetaFsync {
		return t.ReplaceFile(path)
	}

	mr, err := serialize(t)
	if err != nil {
		return err
	}

	if err := ioutils.WriteToFileFromReaderAtomicallyNoSync(path, mr); err != nil {
		return fmt.Errorf("failed to replace metadata file: %w", err)
	}

	return nil
}
