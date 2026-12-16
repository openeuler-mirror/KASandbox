//go:build linux

package template

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type stubTemplateFile struct {
	path   string
	closed atomic.Int32
}

func (f *stubTemplateFile) Path() string { return f.path }
func (f *stubTemplateFile) Close() error {
	f.closed.Add(1)

	return nil
}

func TestPreparedFileConcurrentLinkAndRecovery(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	src := filepath.Join(root, "snapfile")
	require.NoError(t, os.WriteFile(src, []byte("archive"), 0o600))

	var prepares atomic.Int32
	prepare := func(_ string, dir string) error {
		prepares.Add(1)
		if err := os.WriteFile(filepath.Join(dir, "state"), []byte("vm-state"), 0o600); err != nil {
			return err
		}

		return os.WriteFile(filepath.Join(dir, "memory"), []byte("vm-mem"), 0o600)
	}

	pf := &PreparedFile{File: &stubTemplateFile{path: src}}
	t.Cleanup(func() { _ = pf.Close() })

	// Concurrent restores should prepare once and link in parallel.
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		target := filepath.Join(root, "restore-"+filepath.Base(t.TempDir()))
		require.NoError(t, os.MkdirAll(target, 0o755))
		wg.Go(func() {
			errs <- pf.LinkPreparedDir(target, prepare)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int32(1), prepares.Load())

	// An active prepared cache must survive startup orphan cleanup while locked.
	require.NoError(t, cleanupPreparedSnapshots(root))
	require.DirExists(t, pf.dir)

	// Simulate external damage to a cached file; LinkPreparedDir drops the cache
	// and the subsequent restore prepares a fresh copy.
	require.NoError(t, os.Remove(filepath.Join(pf.dir, "state")))
	damagedTarget := filepath.Join(root, "restore-damaged")
	require.NoError(t, os.MkdirAll(damagedTarget, 0o755))
	require.Error(t, pf.LinkPreparedDir(damagedTarget, prepare))

	recoveredTarget := filepath.Join(root, "restore-recovered")
	require.NoError(t, os.MkdirAll(recoveredTarget, 0o755))
	require.NoError(t, pf.LinkPreparedDir(recoveredTarget, prepare))
	require.Equal(t, int32(2), prepares.Load())
	data, err := os.ReadFile(filepath.Join(recoveredTarget, "state"))
	require.NoError(t, err)
	require.Equal(t, "vm-state", string(data))

	// Closing removes the prepared directory.
	cachedDir := pf.dir
	require.NoError(t, pf.Close())
	require.NoDirExists(t, cachedDir)
}

func TestCleanupPreparedSnapshotsRemovesOrphan(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	orphan := filepath.Join(root, preparedSnapshotPrefix+"orphan")
	require.NoError(t, os.MkdirAll(orphan, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(orphan, preparedSnapshotOwner), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(orphan, "state"), []byte("old"), 0o400))

	require.NoError(t, cleanupPreparedSnapshots(root))
	require.NoDirExists(t, orphan)
}

func TestCleanupPreparedSnapshotsHandlesStagingDirs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	// Abandoned staging dir with unlocked owner lock should be removed.
	orphanStaging := filepath.Join(root, preparedSnapshotStagingPrefix+"orphan")
	require.NoError(t, os.MkdirAll(orphanStaging, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(orphanStaging, preparedSnapshotOwner), nil, 0o600))

	// Empty staging dir from a crash before .owner.lock creation should be removed.
	emptyStaging := filepath.Join(root, preparedSnapshotStagingPrefix+"empty")
	require.NoError(t, os.MkdirAll(emptyStaging, 0o755))

	// Active staging dir holding flock must survive cleanup.
	activeStaging := filepath.Join(root, preparedSnapshotStagingPrefix+"active")
	require.NoError(t, os.MkdirAll(activeStaging, 0o755))
	owner, err := os.OpenFile(filepath.Join(activeStaging, preparedSnapshotOwner), os.O_CREATE|os.O_RDWR, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Close() })
	require.NoError(t, unix.Flock(int(owner.Fd()), unix.LOCK_EX|unix.LOCK_NB))

	require.NoError(t, cleanupPreparedSnapshots(root))
	require.NoDirExists(t, orphanStaging)
	require.NoDirExists(t, emptyStaging)
	require.DirExists(t, activeStaging)
}

func TestPreparedFileClosePreparedKeepsUnderlyingFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	src := filepath.Join(root, "snapfile")
	require.NoError(t, os.WriteFile(src, []byte("archive"), 0o600))

	stub := &stubTemplateFile{path: src}
	pf := &PreparedFile{File: stub}

	target := filepath.Join(root, "restore")
	require.NoError(t, os.MkdirAll(target, 0o755))
	require.NoError(t, pf.LinkPreparedDir(target, func(_ string, dir string) error {
		return os.WriteFile(filepath.Join(dir, "state"), []byte("vm-state"), 0o600)
	}))
	cachedDir := pf.dir
	require.DirExists(t, cachedDir)

	// ClosePrepared drops only the expanded directory and leaves the underlying snapfile open.
	require.NoError(t, pf.ClosePrepared())
	require.NoDirExists(t, cachedDir)
	require.Equal(t, int32(0), stub.closed.Load())
	require.ErrorIs(t, pf.LinkPreparedDir(target, func(string, string) error { return nil }), os.ErrClosed)

	// Subsequent Close still closes the underlying file exactly once.
	require.NoError(t, pf.Close())
	require.Equal(t, int32(1), stub.closed.Load())
	require.NoError(t, pf.Close())
	require.Equal(t, int32(1), stub.closed.Load())
}
