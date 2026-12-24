//go:build linux

package fc

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//nolint:paralleltest // sets trackDirtyPagesEnabled and FC_TRACK_DIRTY_PAGES
func TestTrackDirtyPagesEnabledFollowsTheBinary(t *testing.T) {
	saved := trackDirtyPagesEnabled
	t.Cleanup(func() { trackDirtyPagesEnabled = saved })
	dir := t.TempDir()
	stock := filepath.Join(dir, "stock")
	require.NoError(t, os.WriteFile(stock, []byte("snapshot_type snapshot_path mem_file_path"), 0o755))
	withCheckpoints := filepath.Join(dir, "checkpoints")
	require.NoError(t, os.WriteFile(withCheckpoints, []byte("snapshot_type snapshot_path mem_file_path dirty_bitmap_path"), 0o755))
	t.Setenv("FC_TRACK_DIRTY_PAGES", "")
	require.NoError(t, os.Unsetenv("FC_TRACK_DIRTY_PAGES"))
	// Unset, it follows the hardware, and then the binary.
	trackDirtyPagesEnabled = true
	assert.False(t, TrackDirtyPagesEnabled(stock))
	assert.True(t, TrackDirtyPagesEnabled(withCheckpoints))
	assert.False(t, TrackDirtyPagesEnabled(filepath.Join(dir, "missing")))
	trackDirtyPagesEnabled = false
	assert.False(t, TrackDirtyPagesEnabled(withCheckpoints))
	// Forced on, every binary gets it.
	t.Setenv("FC_TRACK_DIRTY_PAGES", "true")
	trackDirtyPagesEnabled = true
	assert.True(t, TrackDirtyPagesEnabled(stock))
}

// The assertions hold whatever hardware the test host has, which is the point
// of the policy: the HDBSS switch suppresses or makes explicit only the
// hardware route, and FC_TRACK_DIRTY_PAGES still overrides both.
//
//nolint:paralleltest // resolveTrackDirtyPages reads the environment
func TestResolveTrackDirtyPagesHDBSSSwitch(t *testing.T) {
	t.Setenv("FC_TRACK_DIRTY_PAGES", "")
	require.NoError(t, os.Unsetenv("FC_TRACK_DIRTY_PAGES"))
	require.NoError(t, os.Unsetenv("FC_ENABLE_HDBSS"))

	hw := hardwareDirtyTracking()

	on, reason := resolveTrackDirtyPages()
	assert.Equal(t, hw, on, "unset follows the hardware: %s", reason)

	t.Setenv("FC_ENABLE_HDBSS", "0")
	on, reason = resolveTrackDirtyPages()
	assert.False(t, on, "0 suppresses the hardware route even on an HDBSS host: %s", reason)

	t.Setenv("FC_ENABLE_HDBSS", "false")
	on, _ = resolveTrackDirtyPages()
	assert.False(t, on, "false spells the same")

	t.Setenv("FC_ENABLE_HDBSS", "1")
	on, reason = resolveTrackDirtyPages()
	assert.Equal(t, hw, on, "1 makes the hardware default explicit, so it still needs the hardware: %s", reason)

	t.Setenv("FC_ENABLE_HDBSS", "maybe")
	on, _ = resolveTrackDirtyPages()
	assert.Equal(t, hw, on, "an unrecognized value keeps the default")

	t.Setenv("FC_ENABLE_HDBSS", "1")
	t.Setenv("FC_TRACK_DIRTY_PAGES", "true")
	on, _ = resolveTrackDirtyPages()
	assert.True(t, on, "FC_TRACK_DIRTY_PAGES overrides the HDBSS switch")

	t.Setenv("FC_ENABLE_HDBSS", "0")
	t.Setenv("FC_TRACK_DIRTY_PAGES", "false")
	on, _ = resolveTrackDirtyPages()
	assert.False(t, on, "FC_TRACK_DIRTY_PAGES=false wins over FC_ENABLE_HDBSS=1 too")

	// The repo's boolean spellings, so a "1" written beside switches that
	// read them is not a silent off with full-capture checkpoints.
	t.Setenv("FC_TRACK_DIRTY_PAGES", "1")
	on, reason = resolveTrackDirtyPages()
	assert.True(t, on, "1 arms tracking the way every other switch reads it: %s", reason)

	t.Setenv("FC_TRACK_DIRTY_PAGES", " TRUE ")
	on, _ = resolveTrackDirtyPages()
	assert.True(t, on, "case and surrounding space are spelling, not meaning")

	t.Setenv("FC_TRACK_DIRTY_PAGES", "maybe")
	on, _ = resolveTrackDirtyPages()
	assert.False(t, on, "a value outside both spellings keeps the exact-match rule: off")
}

// The unified switch decides alone when set — the assertions below hold on
// any host, which is the point of having one spelling for the choice.
//
//nolint:paralleltest // resolveTrackDirtyPages reads the environment
func TestResolveTrackDirtyPagesUnifiedSwitch(t *testing.T) {
	for _, name := range []string{"FC_TRACK_DIRTY_PAGES", "FC_ENABLE_HDBSS", "FC_DIRTY_TRACKING"} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}

	hw := hardwareDirtyTracking()

	// auto is the default made explicit, so it still follows the hardware.
	t.Setenv("FC_DIRTY_TRACKING", "auto")
	on, reason := resolveTrackDirtyPages()
	assert.Equal(t, hw, on, "auto follows the hardware: %s", reason)

	// software is the whole point on a host without HDBSS: armed, hardware skipped.
	t.Setenv("FC_DIRTY_TRACKING", "software")
	on, reason = resolveTrackDirtyPages()
	assert.True(t, on, "software arms tracking on any host: %s", reason)

	// off is off, even where the hardware would have said yes.
	t.Setenv("FC_DIRTY_TRACKING", "off")
	on, reason = resolveTrackDirtyPages()
	assert.False(t, on, "off disarms tracking on any host: %s", reason)

	// hardware demands the hardware, whatever this host has: armed either
	// way, and Firecracker enforces the demand per VM.
	t.Setenv("FC_DIRTY_TRACKING", "hardware")
	on, reason = resolveTrackDirtyPages()
	assert.True(t, on, "hardware arms tracking on any host; Firecracker enforces per VM: %s", reason)
	if !hw {
		assert.Contains(t, reason, "absent", "a host without HDBSS is named in the reason")
	}

	// Case and surrounding space are spelling, not meaning.
	t.Setenv("FC_DIRTY_TRACKING", "  SOFTWARE ")
	on, _ = resolveTrackDirtyPages()
	assert.True(t, on, "software however spelled")

	// Set, it overrides both legacy switches.
	t.Setenv("FC_DIRTY_TRACKING", "software")
	t.Setenv("FC_TRACK_DIRTY_PAGES", "false")
	t.Setenv("FC_ENABLE_HDBSS", "0")
	on, _ = resolveTrackDirtyPages()
	assert.True(t, on, "the unified switch overrides FC_TRACK_DIRTY_PAGES and FC_ENABLE_HDBSS")

	// An unrecognized value is ignored as if unset, but says so — and the
	// legacy chain decides under it.
	t.Setenv("FC_DIRTY_TRACKING", "sometimes")
	on, reason = resolveTrackDirtyPages()
	assert.Contains(t, reason, "ignored as if unset", "the reason names the ignored value")
	assert.False(t, on, "a typo keeps the unset default, here the legacy chain's: %s", reason)

	require.NoError(t, os.Unsetenv("FC_TRACK_DIRTY_PAGES"))
	require.NoError(t, os.Unsetenv("FC_ENABLE_HDBSS"))
	on, reason = resolveTrackDirtyPages()
	assert.Equal(t, hw, on, "nothing valid left to decide, the hardware does: %s", reason)

	t.Setenv("FC_TRACK_DIRTY_PAGES", "true")
	on, _ = resolveTrackDirtyPages()
	assert.True(t, on, "legacy still decides under an ignored value")
}

// dirtyTrackingForced carries the positions whose whole point is the
// tracking itself past the checkpoint-API gate on the binary.
//
//nolint:paralleltest // dirtyTrackingForced reads the environment
func TestDirtyTrackingForced(t *testing.T) {
	for _, name := range []string{"FC_TRACK_DIRTY_PAGES", "FC_DIRTY_TRACKING"} {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}

	assert.False(t, dirtyTrackingForced(), "nothing set: the binary decides")

	t.Setenv("FC_TRACK_DIRTY_PAGES", "false")
	assert.True(t, dirtyTrackingForced(), "FC_TRACK_DIRTY_PAGES with any value is the forced position")

	require.NoError(t, os.Unsetenv("FC_TRACK_DIRTY_PAGES"))
	t.Setenv("FC_DIRTY_TRACKING", "software")
	assert.True(t, dirtyTrackingForced(), "software's whole point is the tracking")

	t.Setenv("FC_DIRTY_TRACKING", "hardware")
	assert.True(t, dirtyTrackingForced(), "hardware's whole point is the tracking")

	t.Setenv("FC_DIRTY_TRACKING", "auto")
	assert.False(t, dirtyTrackingForced(), "auto leaves the binary gate to decide")

	t.Setenv("FC_DIRTY_TRACKING", "off")
	assert.False(t, dirtyTrackingForced(), "off never reaches the gate")
}

func TestFirecrackerBinaryMarkers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		marker   string
		supports func(path string) bool
	}{
		{"use_memfd", func(path string) bool { return FCSupportsMemfd("v1.14.4", path) }},
		{"dirty_bitmap_path", FCSupportsCheckpoints},
		{"use_sync_wp", FCSupportsSyncWP},
		{fcTapFDEnv, func(path string) bool { return firecrackerHas(path, fcTapFDEnv) }},
	} {
		t.Run(tc.marker, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "firecracker")
			require.NoError(t, os.WriteFile(path, []byte("an older build"), 0o755))
			require.False(t, tc.supports(path))
			// A binary replaced in place is read again.
			require.NoError(t, os.WriteFile(path, []byte("a newer build that reads "+tc.marker), 0o755))
			require.True(t, tc.supports(path))
			require.False(t, tc.supports(filepath.Join(t.TempDir(), "missing")))
		})
	}
}

// The uffd handler closes on a minor fault, so a binary that registers the memfd for them must not get one.
func TestMemfdIsNotAskedOfABinaryWithMinorFaults(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "firecracker")
	require.NoError(t, os.WriteFile(path, []byte("use_memfd uffd_minor"), 0o755))
	require.False(t, FCSupportsMemfd("v1.14.4", path))
}

func TestFirecrackerTakesTapFDSharesOneProbe(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "firecracker")
	require.NoError(t, os.WriteFile(path, []byte("a build that reads "+fcTapFDEnv), 0o755))
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { assert.True(t, firecrackerHas(path, fcTapFDEnv)) })
	}
	wg.Wait()
	entries := 0
	fcBinaryMarkers.Range(func(k, _ any) bool {
		if k.(fcBinaryKey).path == path {
			entries++
		}

		return true
	})
	require.Equal(t, 1, entries)
	// A directory passes the stat but not the read, so it is not remembered.
	dir := t.TempDir()
	require.False(t, firecrackerHas(dir, fcTapFDEnv))
	fcBinaryMarkers.Range(func(k, _ any) bool {
		assert.NotEqual(t, dir, k.(fcBinaryKey).path)

		return true
	})
}
