package sandbox

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMemorySnapshotExpediteExport(t *testing.T) {
	t.Parallel()

	// No export comparing in the background, e.g. a filesystem-only pause.
	MemorySnapshot{}.ExpediteExport()

	calls := 0
	m := MemorySnapshot{memorySnapshotExt: memorySnapshotExt{expedite: func() { calls++ }}}
	m.ExpediteExport()
	m.ExpediteExport()
	assert.Equal(t, 2, calls, "every call is passed on; the export itself closes its channel only once")
}
