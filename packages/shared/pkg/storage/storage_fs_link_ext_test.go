//go:build linux

package storage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func inode(t *testing.T, path string) uint64 {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err)

	return info.Sys().(*syscall.Stat_t).Ino
}

func TestStoreFileLink(t *testing.T) {
	old := fsStoreLink
	t.Cleanup(func() { fsStoreLink = old })

	dir := t.TempDir()
	src := filepath.Join(dir, "cache-diff")
	data := []byte("memory diff of a snapshot")
	require.NoError(t, os.WriteFile(src, data, 0o644))
	objDir := filepath.Join(dir, "build-id")
	require.NoError(t, os.Mkdir(objDir, 0o755))
	dst := filepath.Join(objDir, MemfileName)

	// Off: the caller copies.
	fsStoreLink = false
	_, linked := storeFileLink(src, dst)
	require.False(t, linked)
	require.NoFileExists(t, dst)

	fsStoreLink = true

	// Only the memfile object is linked.
	_, linked = storeFileLink(src, filepath.Join(objDir, RootfsName))
	require.False(t, linked)

	// A missing source falls back to the copy and leaves nothing behind.
	_, linked = storeFileLink(filepath.Join(dir, "missing"), dst)
	require.False(t, linked)
	require.NoFileExists(t, dst)

	// An existing object is replaced by the link, not written through.
	require.NoError(t, os.WriteFile(dst, []byte("old object"), 0o644))
	oldIno := inode(t, dst)
	n, linked := storeFileLink(src, dst)
	require.True(t, linked)
	require.Equal(t, int64(len(data)), n)
	require.Equal(t, inode(t, src), inode(t, dst))
	require.NotEqual(t, oldIno, inode(t, dst))
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, data, got)

	// The temporary name is gone.
	tmp, err := filepath.Glob(dst + ".link-*")
	require.NoError(t, err)
	require.Empty(t, tmp)

	// Removing the cache name keeps the object.
	require.NoError(t, os.Remove(src))
	got, err = os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, data, got)
}

func TestStoreFileLinkFailsBack(t *testing.T) {
	old := fsStoreLink
	t.Cleanup(func() { fsStoreLink = old })
	fsStoreLink = true

	dir := t.TempDir()
	src := filepath.Join(dir, "cache-diff")
	require.NoError(t, os.WriteFile(src, []byte("x"), 0o644))
	objDir := filepath.Join(dir, "build-id")
	require.NoError(t, os.Mkdir(objDir, 0o755))
	dst := filepath.Join(objDir, MemfileName)

	// A directory the link cannot be made in makes the caller copy.
	require.NoError(t, os.Chmod(objDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(objDir, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory mode")
	}
	_, linked := storeFileLink(src, dst)
	require.False(t, linked)
	require.NoFileExists(t, dst)
}

// The source's data is written back before the object gets its name, and a
// source that cannot be synced is copied as before instead of linked.
//
//nolint:paralleltest // replaces the package's fsStoreLink and syncFileData
func TestStoreFileLinkSyncsTheSourceFirst(t *testing.T) {
	oldLink, oldSync := fsStoreLink, syncFileData
	t.Cleanup(func() { fsStoreLink, syncFileData = oldLink, oldSync })
	fsStoreLink = true

	dir := t.TempDir()
	src := filepath.Join(dir, "cache-diff")
	require.NoError(t, os.WriteFile(src, []byte("memory diff"), 0o644))
	dst := filepath.Join(dir, MemfileName)

	var synced []string
	syncFileData = func(path string) error {
		require.NoFileExists(t, dst, "synced before the object exists")
		synced = append(synced, path)

		return oldSync(path)
	}
	_, linked := storeFileLink(src, dst)
	require.True(t, linked)
	require.Equal(t, []string{src}, synced)
	require.Equal(t, inode(t, src), inode(t, dst))

	require.NoError(t, os.Remove(dst))
	syncFileData = func(string) error { return syscall.EIO }
	_, linked = storeFileLink(src, dst)
	require.False(t, linked, "a source that cannot be synced is copied")
	require.NoFileExists(t, dst)
}
