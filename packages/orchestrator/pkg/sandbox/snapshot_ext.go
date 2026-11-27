//go:build linux

package sandbox

import (
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
)

// ExpediteExport tells the memory export of this snapshot that a resume
// waits for it: its background comparison of unchanged blocks stops queueing
// for the slots it shares with the exports of other pauses
// (E2B_SKIP_UNCHANGED_MAX_BLOCKS). It does nothing when the export compares
// nothing in the background, and it is safe to call more than once.
func (m MemorySnapshot) ExpediteExport() {
	if m.expedite != nil {
		m.expedite()
	}
}

// snapshotExt is embedded in Snapshot.
type snapshotExt struct {
	// Files is the cache directory Snapfile and Metafile were written to, or
	// nil. The template cache entry made from the snapshot takes it over and
	// removes it when the entry is evicted.
	Files *storage.CachePaths

	// numaHome is the home node of the paused sandbox, which the upload copies
	// the files to local storage on.
	numaHome numaspread.Home
}
