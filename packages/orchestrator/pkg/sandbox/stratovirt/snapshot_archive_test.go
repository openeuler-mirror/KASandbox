//go:build linux

package stratovirt

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/template"
)

type stubSnapFile struct {
	path string
}

func (f *stubSnapFile) Path() string { return f.path }
func (f *stubSnapFile) Close() error { return nil }

func TestRestoreSnapshotFilesUsesPreparedCacheAndFallsBack(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	srcDir := filepath.Join(root, "src")
	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, stateFile), []byte("state-data"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, memoryFile), []byte("mem-data"), 0o600))

	archivePath := filepath.Join(root, "snapfile")
	require.NoError(t, packSnapshot(srcDir, archivePath))

	pf := &template.PreparedFile{File: &stubSnapFile{path: archivePath}}
	t.Cleanup(func() { _ = pf.Close() })

	restore1 := filepath.Join(root, "restore-1")
	require.NoError(t, os.MkdirAll(restore1, 0o755))
	require.NoError(t, restoreSnapshotFiles(pf, restore1))

	restore2 := filepath.Join(root, "restore-2")
	require.NoError(t, os.MkdirAll(restore2, 0o755))
	require.NoError(t, restoreSnapshotFiles(pf, restore2))

	info1, err := os.Stat(filepath.Join(restore1, stateFile))
	require.NoError(t, err)
	info2, err := os.Stat(filepath.Join(restore2, stateFile))
	require.NoError(t, err)
	require.True(t, os.SameFile(info1, info2), "restores should hard-link the same cached state file")

	// Closing the prepared cache forces fallback to direct unpack.
	require.NoError(t, pf.Close())
	restore3 := filepath.Join(root, "restore-3")
	require.NoError(t, os.MkdirAll(restore3, 0o755))
	require.NoError(t, restoreSnapshotFiles(pf, restore3))
	got, err := os.ReadFile(filepath.Join(restore3, stateFile))
	require.NoError(t, err)
	require.Equal(t, "state-data", string(got))
}
