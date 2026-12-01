package server

import (
	"os"
	"sync"
)

// E2B_CHECKPOINT_EXPEDITE_EXPORT=1 expedites the export of a resume-fresh checkpoint's snapshot: the resume waits for
// its diff header, so the shared E2B_SKIP_UNCHANGED_MAX_BLOCKS bound would queue it behind every other comparison.
var checkpointExpediteExport = os.Getenv("E2B_CHECKPOINT_EXPEDITE_EXPORT") == "1"

// pausedExports maps the build of a pause whose memory export may still run to its ExpediteExport, until the snapshot's
// upload ends: a resume of it here waits for the memfile header while holding its starting slot. The prefetch harvest's
// throwaway resume does not expedite: it follows every pause, and would undo the bound.
var pausedExports sync.Map // build ID -> func()

// trackPausedExport records expedite for build and returns the function that forgets it.
func trackPausedExport(build string, expedite func()) func() {
	if build == "" || expedite == nil {
		return func() {}
	}
	pausedExports.Store(build, expedite)

	return func() { pausedExports.Delete(build) }
}

// expeditePausedExport calls the ExpediteExport recorded for build; it is safe to repeat and after the export ended.
func expeditePausedExport(build string) {
	if v, ok := pausedExports.Load(build); ok {
		v.(func())()
	}
}
