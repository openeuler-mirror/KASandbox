//go:build linux

package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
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
	t.Cleanup(func() { require.NoError(t, WaitLinkWriteBacks(context.Background())) })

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
	// A directory the link cannot be made in makes the caller copy: one that
	// does not exist, which fails for root too, where a mode would not.
	dst := filepath.Join(dir, "build-id-not-created", MemfileName)

	_, linked := storeFileLink(src, dst)
	require.False(t, linked)
	require.NoFileExists(t, dst)
}

// xattrsOn skips the test where dir's file system keeps no user xattrs.
func xattrsOn(t *testing.T, dir string) {
	t.Helper()

	p := filepath.Join(dir, "xattr-probe")
	require.NoError(t, os.WriteFile(p, nil, 0o644))
	if err := unix.Setxattr(p, "user.e2b.probe", []byte("1"), 0); err != nil {
		t.Skipf("no user xattrs in %s: %v", dir, err)
	}
	require.NoError(t, os.Remove(p))
}

func unsyncedMark(t *testing.T, path string) string {
	t.Helper()

	m, err := getUnsyncedXattr(path)
	require.NoError(t, err)

	return m
}

func fakeBootID(t *testing.T, id string) {
	t.Helper()

	p := filepath.Join(t.TempDir(), "boot_id")
	require.NoError(t, os.WriteFile(p, []byte(id+"\n"), 0o644))
	old := bootIDPath
	bootIDPath = p
	t.Cleanup(func() { bootIDPath = old })
}

// resetLateSyncHurry gives the next write-backs their delay again after a
// WaitLinkWriteBacks ended it.
func resetLateSyncHurry() {
	lateSyncHurry.Lock()
	defer lateSyncHurry.Unlock()
	lateSyncHurry.ch = make(chan struct{})
	lateSyncHurry.closed = false
}

// syncedInodes replaces syncFile with one that records the inode of every file
// it writes back.
func syncedInodes(t *testing.T) func() []uint64 {
	t.Helper()

	var mu sync.Mutex
	var inodes []uint64
	writeBack := syncFile
	syncFile = func(f *os.File) error {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		mu.Lock()
		inodes = append(inodes, info.Sys().(*syscall.Stat_t).Ino)
		mu.Unlock()

		return writeBack(f)
	}

	return func() []uint64 {
		mu.Lock()
		defer mu.Unlock()

		return append([]uint64(nil), inodes...)
	}
}

// linkTestFiles turns the link on for the test, with no delay before the
// write-back, and returns its directory, a source and the memfile object it
// is to be stored as.
func linkTestFiles(t *testing.T) (dir, src, dst string) {
	t.Helper()

	oldLink, oldNoSync, oldSync, oldMark, oldDelay := fsStoreLink, fsStoreLinkNoSync, syncFile, markUnsynced, lateSyncDelay
	t.Cleanup(func() {
		fsStoreLink, fsStoreLinkNoSync, syncFile, markUnsynced, lateSyncDelay = oldLink, oldNoSync, oldSync, oldMark, oldDelay
	})
	t.Cleanup(func() { require.NoError(t, WaitLinkWriteBacks(context.Background())) })
	fsStoreLink = true
	lateSyncDelay = 0
	resetLateSyncHurry()

	dir = t.TempDir()
	src = filepath.Join(dir, "cache-diff")
	require.NoError(t, os.WriteFile(src, []byte("memory diff"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "build-id"), 0o755))

	return dir, src, filepath.Join(dir, "build-id", MemfileName)
}

// The object gets its name before its data is written back: StoreFile returns
// while the write-back waits, and the object carries the boot ID until the
// write-back of that inode is done.
//
//nolint:paralleltest // replaces the package's link switches
func TestStoreFileLinkWritesBackAfterTheLink(t *testing.T) {
	dir, src, dst := linkTestFiles(t)
	xattrsOn(t, dir)
	fakeBootID(t, "boot-a")

	release := make(chan struct{})
	var mu sync.Mutex
	var synced []uint64
	writeBack := syncFile
	syncFile = func(f *os.File) error {
		<-release
		info, err := f.Stat()
		if err != nil {
			return err
		}
		mu.Lock()
		synced = append(synced, info.Sys().(*syscall.Stat_t).Ino)
		mu.Unlock()

		return writeBack(f)
	}

	_, linked := storeFileLink(src, dst)
	require.True(t, linked, "linked while the write-back waits")
	require.Equal(t, "boot-a", unsyncedMark(t, dst))

	close(release)
	require.NoError(t, WaitLinkWriteBacks(t.Context()))
	require.Empty(t, unsyncedMark(t, dst), "unmarked once written back")
	require.Equal(t, []uint64{inode(t, dst)}, synced)
}

// A write-back that fails leaves the mark for the next start.
//
//nolint:paralleltest // replaces the package's link switches
func TestStoreFileLinkKeepsTheMarkWhenTheWriteBackFails(t *testing.T) {
	dir, src, dst := linkTestFiles(t)
	xattrsOn(t, dir)
	fakeBootID(t, "boot-a")
	syncFile = func(*os.File) error { return syscall.EIO }

	_, linked := storeFileLink(src, dst)
	require.True(t, linked)
	require.NoError(t, WaitLinkWriteBacks(t.Context()))
	require.Equal(t, "boot-a", unsyncedMark(t, dst))
}

// Without a mark (no user xattrs, no boot ID) the data is written back before
// the object gets its name, as before, and a source that cannot be written
// back is copied instead.
//
//nolint:paralleltest // replaces the package's link switches
func TestStoreFileLinkWithoutAMarkWritesBackFirst(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{"no xattrs", func(*testing.T) {
			markUnsynced = func(*os.File, string) error { return errors.ErrUnsupported }
		}},
		{"no boot ID", func(t *testing.T) {
			t.Helper()
			old := bootIDPath
			bootIDPath = filepath.Join(t.TempDir(), "missing")
			t.Cleanup(func() { bootIDPath = old })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, src, dst := linkTestFiles(t)
			tc.setup(t)

			writeBack := syncFile
			var calls int
			var existed bool
			syncFile = func(f *os.File) error {
				calls++
				if _, err := os.Stat(dst); err == nil {
					existed = true
				}

				return writeBack(f)
			}
			_, linked := storeFileLink(src, dst)
			require.True(t, linked)
			require.Equal(t, 1, calls)
			require.False(t, existed, "written back before the object exists")
			require.Empty(t, unsyncedMark(t, dst))

			require.NoError(t, os.Remove(dst))
			syncFile = func(*os.File) error { return syscall.EIO }
			_, linked = storeFileLink(src, dst)
			require.False(t, linked, "a source that cannot be written back is copied")
			require.NoFileExists(t, dst)
		})
	}
}

// E2B_FS_STORE_LINK_NO_SYNC links without writing anything back and without
// the mark.
//
//nolint:paralleltest // replaces the package's link switches
func TestStoreFileLinkNoSync(t *testing.T) {
	dir, src, dst := linkTestFiles(t)
	xattrsOn(t, dir)
	fakeBootID(t, "boot-a")
	fsStoreLinkNoSync = true
	syncFile = func(*os.File) error {
		t.Error("written back with E2B_FS_STORE_LINK_NO_SYNC")

		return nil
	}

	_, linked := storeFileLink(src, dst)
	require.True(t, linked)
	require.NoError(t, WaitLinkWriteBacks(t.Context()))
	require.Empty(t, unsyncedMark(t, dst))
	require.Equal(t, inode(t, src), inode(t, dst))
}

// A source marked and then not linked after all is unmarked: the caller
// copies it.
//
//nolint:paralleltest // replaces the package's link switches
func TestStoreFileLinkUnmarksASourceItDidNotLink(t *testing.T) {
	dir, src, _ := linkTestFiles(t)
	xattrsOn(t, dir)
	fakeBootID(t, "boot-a")

	_, linked := storeFileLink(src, filepath.Join(dir, "build-id-not-created", MemfileName))
	require.False(t, linked)
	require.Empty(t, unsyncedMark(t, src))
}

// The start after a stop writes back the objects marked in this boot and
// removes the ones marked in another: their data may not be on the disk.
//
//nolint:paralleltest // replaces the package's write-back
func TestRecoverLinkedObjects(t *testing.T) {
	root := t.TempDir()
	xattrsOn(t, root)
	fakeBootID(t, "boot-b")

	object := func(build, name, mark string) string {
		require.NoError(t, os.MkdirAll(filepath.Join(root, build), 0o755))
		p := filepath.Join(root, build, name)
		require.NoError(t, os.WriteFile(p, []byte(build), 0o644))
		if mark != "" {
			f, err := os.Open(p)
			require.NoError(t, err)
			require.NoError(t, setUnsyncedXattr(f, mark))
			require.NoError(t, f.Close())
		}

		return p
	}
	thisBoot := object("b1", MemfileName, "boot-b")
	lastBoot := object("b2", MemfileName, "boot-a")
	clean := object("b3", MemfileName, "")
	notAMemfile := object("b4", SnapfileName, "boot-a")

	oldSync := syncFile
	t.Cleanup(func() { syncFile = oldSync })
	var synced []string
	syncFile = func(f *os.File) error {
		synced = append(synced, f.Name())

		return oldSync(f)
	}

	writtenBack, removed, errs := RecoverLinkedObjects(root, filepath.Join(root, "missing"))
	require.Empty(t, errs)
	require.Equal(t, 1, writtenBack)
	require.Equal(t, 1, removed)
	require.Equal(t, []string{thisBoot}, synced)
	require.FileExists(t, thisBoot)
	require.Empty(t, unsyncedMark(t, thisBoot))
	require.NoFileExists(t, lastBoot)
	require.FileExists(t, clean)
	require.Equal(t, "boot-a", unsyncedMark(t, notAMemfile), "only memfile objects are linked")

	// Without a boot ID nothing is touched.
	bootIDPath = filepath.Join(t.TempDir(), "missing")
	again := object("b5", MemfileName, "boot-a")
	_, _, errs = RecoverLinkedObjects(root)
	require.Len(t, errs, 1)
	require.FileExists(t, again)
}

// The write-back waits lateSyncDelay: the kernel writes most of the data back
// meanwhile, and the snapshots that follow do not wait behind the fsync.
//
//nolint:paralleltest // replaces the package's link switches
func TestStoreFileLinkWritesBackAfterTheDelay(t *testing.T) {
	dir, src, dst := linkTestFiles(t)
	xattrsOn(t, dir)
	fakeBootID(t, "boot-a")
	lateSyncDelay = 300 * time.Millisecond
	synced := syncedInodes(t)

	start := time.Now()
	_, linked := storeFileLink(src, dst)
	require.True(t, linked)
	time.Sleep(100 * time.Millisecond)
	require.Empty(t, synced(), "not written back within the delay")
	require.Equal(t, "boot-a", unsyncedMark(t, dst))

	require.Eventually(t, func() bool { return len(synced()) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.GreaterOrEqual(t, time.Since(start), lateSyncDelay)
	require.Eventually(t, func() bool { return unsyncedMark(t, dst) == "" }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []uint64{inode(t, dst)}, synced())
}

// A graceful stop does not wait out the delay: WaitLinkWriteBacks ends it.
//
//nolint:paralleltest // replaces the package's link switches
func TestWaitLinkWriteBacksEndsTheDelay(t *testing.T) {
	dir, src, dst := linkTestFiles(t)
	xattrsOn(t, dir)
	fakeBootID(t, "boot-a")
	lateSyncDelay = time.Hour

	_, linked := storeFileLink(src, dst)
	require.True(t, linked)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, WaitLinkWriteBacks(ctx))
	require.Less(t, time.Since(start), 5*time.Second)
	require.Empty(t, unsyncedMark(t, dst))
}

// An object replaced while its write-back waited is left to the write-back of
// the file that replaced it, and one removed meanwhile needs none.
//
//nolint:paralleltest // replaces the package's link switches
func TestLateWriteBackOfAReplacedOrRemovedObject(t *testing.T) {
	dir, src, dst := linkTestFiles(t)
	xattrsOn(t, dir)
	fakeBootID(t, "boot-a")
	lateSyncDelay = time.Hour
	synced := syncedInodes(t)

	src2 := filepath.Join(dir, "cache-diff-2")
	require.NoError(t, os.WriteFile(src2, []byte("the next memory diff"), 0o644))
	_, linked := storeFileLink(src, dst)
	require.True(t, linked)
	_, linked = storeFileLink(src2, dst)
	require.True(t, linked)
	require.Equal(t, inode(t, src2), inode(t, dst))

	gone := filepath.Join(dir, "build-id-2", MemfileName)
	require.NoError(t, os.Mkdir(filepath.Dir(gone), 0o755))
	src3 := filepath.Join(dir, "cache-diff-3")
	require.NoError(t, os.WriteFile(src3, []byte("a diff whose object goes"), 0o644))
	_, linked = storeFileLink(src3, gone)
	require.True(t, linked)
	require.NoError(t, os.Remove(gone))

	require.NoError(t, WaitLinkWriteBacks(t.Context()))
	require.Equal(t, []uint64{inode(t, dst)}, synced(), "only the file that is the object now")
	require.Empty(t, unsyncedMark(t, dst))
	require.Equal(t, "boot-a", unsyncedMark(t, src), "the replaced file is no object any more")
}
