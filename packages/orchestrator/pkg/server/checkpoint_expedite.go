package server

import (
	"os"
	"sync"
)

// E2B_CHECKPOINT_EXPEDITE_EXPORT=1 lets a checkpoint that resumes a fresh sandbox from its new snapshot tell
// the memory export of that snapshot that the resume waits for it. The background comparison of unchanged
// blocks of that export then stops queueing for the slots it shares with the exports of other pauses
// (E2B_SKIP_UNCHANGED_MAX_BLOCKS): the resume cannot start before the comparison has produced the diff header,
// so with many checkpoints at once the bound would hold every resume behind the comparisons of all the
// others. Pauses keep the bound, as nothing waits for their exports. Off by default.
var checkpointExpediteExport = os.Getenv("E2B_CHECKPOINT_EXPEDITE_EXPORT") == "1"

// pausedExports maps the build of a paused sandbox whose memory export may
// still run in the background to that export's ExpediteExport, until the
// snapshot's upload ends. A resume of the snapshot on this node waits for its
// memfile header, which resolves only once the background comparison of
// memfd-export-skip-unchanged is done; that comparison shares
// E2B_SKIP_UNCHANGED_MAX_BLOCKS slots with every other pause in flight, and
// the resume holds its starting slot while it waits. Expediting lets the
// comparison of that one export run without the slots. The prefetch harvest's
// throwaway resume does not expedite: it follows every pause, and would undo
// the bound.
var pausedExports sync.Map // build ID -> func()

// trackPausedExport records expedite for build and returns the function that
// forgets it. A nil expedite (no background comparison) records nothing.
func trackPausedExport(build string, expedite func()) func() {
	if build == "" || expedite == nil {
		return func() {}
	}
	pausedExports.Store(build, expedite)

	return func() { pausedExports.Delete(build) }
}

// expeditePausedExport expedites the background memory export of build, if
// one is recorded; ExpediteExport is safe to call more than once and after the
// export ended.
func expeditePausedExport(build string) {
	if v, ok := pausedExports.Load(build); ok {
		v.(func())()
	}
}
