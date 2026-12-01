//go:build linux

package fc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFCSupportsCheckpointsChecksTheBinary(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stock := filepath.Join(dir, "stock")
	require.NoError(t, os.WriteFile(stock, []byte("snapshot_type snapshot_path mem_file_path"), 0o755))
	withCheckpoints := filepath.Join(dir, "checkpoints")
	require.NoError(t, os.WriteFile(withCheckpoints, []byte("snapshot_type snapshot_path mem_file_path dirty_bitmap_path"), 0o755))

	require.False(t, FCSupportsCheckpoints(stock))
	require.True(t, FCSupportsCheckpoints(withCheckpoints))
	require.False(t, FCSupportsCheckpoints(filepath.Join(dir, "missing")))
}

// The Firecracker of fc-versions has no use_sync_wp (patch 0001); one that
// keeps it, as the fork before the patches, takes it.
func TestFCSupportsSyncWPChecksTheBinary(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	patched := filepath.Join(dir, "patched")
	require.NoError(t, os.WriteFile(patched, []byte("backend_path backend_type use_memfd"), 0o755))
	withSyncWP := filepath.Join(dir, "sync-wp")
	require.NoError(t, os.WriteFile(withSyncWP, []byte("backend_path backend_type use_memfd use_sync_wp"), 0o755))

	require.False(t, FCSupportsSyncWP(patched))
	require.True(t, FCSupportsSyncWP(withSyncWP))
	require.False(t, FCSupportsSyncWP(filepath.Join(dir, "missing")))
}
