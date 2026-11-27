//go:build linux

package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestHarvestRun_ReleaseBeforeReap: with E2B_HARVEST_RELEASE_BEFORE_REAP the
// start slot is back before the throwaway is stopped; without it, after.
func TestHarvestRun_ReleaseBeforeReap(t *testing.T) {
	old := harvestReleaseBeforeReap
	t.Cleanup(func() { harvestReleaseBeforeReap = old })

	for _, early := range []bool{false, true} {
		harvestReleaseBeforeReap = early
		p := newHarvestProbe()
		var releasedAtStop bool
		p.inst.onStop = func() { releasedAtStop = p.released }

		_, outcome, err := p.run(t.Context(), true)

		require.NoError(t, err)
		require.Equal(t, harvestSuccess, outcome)
		require.True(t, p.inst.stopped && p.inst.closed, "throwaway must be reaped")
		require.True(t, p.released, "start slot must be released")
		require.Equal(t, early, releasedAtStop)
	}
}
