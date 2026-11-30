package server

import "sync"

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
