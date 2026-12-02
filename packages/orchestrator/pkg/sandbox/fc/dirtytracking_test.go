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
