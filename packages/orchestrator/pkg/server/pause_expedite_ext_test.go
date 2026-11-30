package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A resume of a snapshot whose export still runs expedites that export, and
// only until the snapshot's upload ends.
func TestPausedExportIsExpeditedUntilItsUploadEnds(t *testing.T) {
	t.Parallel()

	calls := 0
	untrack := trackPausedExport("build-expedite-1", func() { calls++ })
	expeditePausedExport("build-expedite-1")
	expeditePausedExport("build-other")
	require.Equal(t, 1, calls)

	untrack()
	expeditePausedExport("build-expedite-1")
	require.Equal(t, 1, calls, "forgotten once the upload ended")

	// Nothing to expedite: nothing recorded.
	trackPausedExport("build-expedite-2", nil)()
	_, ok := pausedExports.Load("build-expedite-2")
	require.False(t, ok)
}
