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
