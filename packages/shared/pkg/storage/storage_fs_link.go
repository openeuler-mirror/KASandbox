package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// E2B_FS_STORE_LINK=1 makes StoreFile of the local storage hard-link the
// memory diff of a snapshot (the memfile object) to its source instead of
// copying it, when both sit under one mount. The source is the node-local
// cache file of the diff: once its export has ended nothing writes it again,
// and the cache only ever removes its own name. Both names then share one
// inode and one page cache, so nothing is copied. The link is made under a
// temporary name next to the object and renamed over it, so an object that
// already exists is replaced, never written through. Any failure (EXDEV
// across mounts, for one) falls back to the copy.
//
// The cache file got its full size up front (a truncate, logged at once) and
// the export writes within it into the page cache: a link alone would make the
// object complete in name and size while its data may not be on disk yet, and
// after a host crash it would read as zeros there, without an error. A copy
// interrupted by a crash leaves no object or a short one instead.
//
// So the source is marked first (unsyncedXattr, the boot ID of the host), then
// linked, and its data is written back lateSyncDelay (35 s) after StoreFile
// returned, which then removes the mark: writing it back before the link held
// a snapshot until its whole memory diff was on disk (1.75 s instead of 0.27 s
// for 100 at once on Kunpeng 950), and writing it back at once slowed the
// snapshots that followed. The mark is a change of the inode's metadata made
// before the link, and a journaling file system (ext4, xfs) commits metadata
// changes in order, so an object that survives a crash still carries a mark
// that was not removed. The next start of the orchestrator
// (RecoverLinkedObjects) writes back the objects still marked with its own
// boot ID, whose data the page cache still holds, and removes those marked
// with another one, whose data may never have reached the disk: a crash
// leaves no object or a whole one, and a host crash loses the objects linked
// in the last 35 s or so. Where the mark cannot be set (no user xattrs, no
// boot ID) the data is written back before the link, as before.
var fsStoreLink = os.Getenv("E2B_FS_STORE_LINK") == "1"

// E2B_FS_STORE_LINK_NO_SYNC=1, for benchmarks, writes nothing back: the source
// is linked without the mark and without an fsync, before or after the link,
// and its data reaches the disk whenever the kernel writes it back. A host
// crash can then leave an object that reads zeros where its data had not.
var fsStoreLinkNoSync = os.Getenv("E2B_FS_STORE_LINK_NO_SYNC") == "1"

// unsyncedXattr marks an object linked before its data was written back. It
// holds the boot ID of the host that made the link.
const unsyncedXattr = "user.e2b.unsynced"

var (
	// lateSyncSlots bounds the write-backs that run after a link.
	lateSyncSlots = make(chan struct{}, 8)
	lateSyncs     sync.WaitGroup

	// bootIDPath and the functions below are variables for the tests.
	bootIDPath = "/proc/sys/kernel/random/boot_id"

	syncFile      = func(f *os.File) error { return f.Sync() }
	markUnsynced  = func(f *os.File, bootID string) error { return setUnsyncedXattr(f, bootID) }
	clearUnsynced = removeUnsyncedXattr
)

// hostBootID is the boot ID of the host, or "" when it cannot be read.
func hostBootID() string {
	b, err := os.ReadFile(bootIDPath)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(b))
}

// storeFileLink links src to dst and returns the size of src; when linked is
// false the caller copies as usual.
func storeFileLink(src, dst string) (int64, bool) {
	if !fsStoreLink || filepath.Base(dst) != MemfileName {
		return 0, false
	}

	f, err := os.Open(src)
	if err != nil {
		fallback.Note(nil, "storage.fs_link", "stat") //nolint:staticcheck // no ctx here

		return 0, false
	}

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		fallback.Note(nil, "storage.fs_link", "stat") //nolint:staticcheck // no ctx here

		return 0, false
	}

	late := false
	if !fsStoreLinkNoSync {
		bootID := hostBootID()
		late = bootID != "" && markUnsynced(f, bootID) == nil
	}
	if !late && !fsStoreLinkNoSync {
		if err := syncFile(f); err != nil {
			f.Close()
			fallback.Note(nil, "storage.fs_link", "fsync_"+fallback.Errno(err)) //nolint:staticcheck // no ctx here

			return 0, false
		}
	}

	tmp := fmt.Sprintf("%s.link-%016x", dst, rand.Uint64())
	if err := os.Link(src, tmp); err != nil {
		unmarkAndClose(f, late)
		fallback.Note(nil, "storage.fs_link", "link_"+fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return 0, false
	}

	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		unmarkAndClose(f, late)
		fallback.Note(nil, "storage.fs_link", "rename_"+fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return 0, false
	}

	if late {
		writeBackLater(f, dst)
	} else {
		f.Close()
	}

	return info.Size(), true
}

// unmarkAndClose undoes the mark of a source that was not linked after all;
// the caller copies it instead.
func unmarkAndClose(f *os.File, marked bool) {
	if marked {
		_ = clearUnsynced(f)
	}
	f.Close()
}

// lateSyncDelay is how long a linked object waits before its write-back. The
// kernel writes dirty pages back on its own once they are 30 s old, looking
// every 5 s (vm.dirty_expire_centisecs, vm.dirty_writeback_centisecs), so by
// then the fsync finds little left to write. Written back at once, it competed
// with the snapshots that followed for the disk and the ext4 journal: on
// Kunpeng 950, 10 snapshots at once took 254 ms instead of 63 ms. A variable
// for the tests.
var lateSyncDelay = 35 * time.Second

// lateSyncHurry ends the delay of the write-backs that wait (a graceful stop).
var lateSyncHurry = struct {
	sync.Mutex
	ch     chan struct{}
	closed bool
}{ch: make(chan struct{})}

func lateSyncHurryChan() chan struct{} {
	lateSyncHurry.Lock()
	defer lateSyncHurry.Unlock()

	return lateSyncHurry.ch
}

func hurryLateSyncs() {
	lateSyncHurry.Lock()
	defer lateSyncHurry.Unlock()
	if !lateSyncHurry.closed {
		close(lateSyncHurry.ch)
		lateSyncHurry.closed = true
	}
}

// writeBackLater writes the data of the object dst, which f was just linked
// as, back after lateSyncDelay and then removes its mark, on one of
// lateSyncSlots. It closes f now and opens dst again then, so that the objects
// waiting hold no descriptor, and leaves alone an object that is gone or was
// replaced meanwhile by another file: that one has a write-back of its own.
// If it fails, the mark stays for the next start of the orchestrator.
func writeBackLater(f *os.File, dst string) {
	linked, err := f.Stat()
	f.Close()
	if err != nil {
		return
	}

	hurry := lateSyncHurryChan()
	lateSyncs.Add(1)
	go func() {
		defer lateSyncs.Done()

		timer := time.NewTimer(lateSyncDelay)
		select {
		case <-timer.C:
		case <-hurry:
			timer.Stop()
		}

		lateSyncSlots <- struct{}{}
		defer func() { <-lateSyncSlots }()

		if err := writeBackObject(dst, linked); err != nil {
			fallback.Note(nil, "storage.fs_link", "late_fsync_"+fallback.Errno(err)) //nolint:staticcheck // no ctx here
			logger.L().Warn(context.Background(), "write-back of a linked memfile object failed; the next start of the orchestrator retries it",
				zap.String("object", dst), zap.Error(err))
		}
	}()
}

// writeBackObject writes dst back and removes its mark, when dst is still the
// file linked.
func writeBackObject(dst string, linked os.FileInfo) error {
	g, err := os.Open(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer g.Close()

	now, err := g.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(now, linked) {
		return nil
	}

	if err := syncFile(g); err != nil {
		return err
	}

	return clearUnsynced(g)
}

// WaitLinkWriteBacks ends the delay of the write-backs that wait and waits
// until they are done, or ctx ends. A graceful stop waits for them, so that a
// reboot after it does not find marked objects to remove.
func WaitLinkWriteBacks(ctx context.Context) error {
	hurryLateSyncs()

	done := make(chan struct{})
	go func() {
		lateSyncs.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RecoverLinkedObjects goes through the memfile objects under roots that are
// still marked as linked before their data was written back: one marked with
// this boot's ID is written back and unmarked (the page cache still holds its
// data, only the orchestrator stopped before it was done); one marked with
// another boot's ID is removed, as its data may never have reached the disk
// before the host went down. It returns how many it wrote back and removed.
func RecoverLinkedObjects(roots ...string) (writtenBack, removed int, errs []error) {
	bootID := hostBootID()
	if bootID == "" {
		return 0, 0, []error{fmt.Errorf("no boot ID in %s: linked objects not checked", bootIDPath)}
	}

	for _, root := range roots {
		walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == root && errors.Is(err, fs.ErrNotExist) {
					return fs.SkipAll
				}
				errs = append(errs, err)

				return nil
			}
			if d.Name() != MemfileName || !d.Type().IsRegular() {
				return nil
			}

			mark, err := getUnsyncedXattr(path)
			if err != nil {
				errs = append(errs, fmt.Errorf("read the mark of %s: %w", path, err))

				return nil
			}

			switch mark {
			case "":
				return nil
			case bootID:
				if err := writeBackNow(path); err != nil {
					errs = append(errs, fmt.Errorf("write back %s: %w", path, err))

					return nil
				}
				writtenBack++
			default:
				if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
					errs = append(errs, fmt.Errorf("remove %s, linked before a reboot: %w", path, err))

					return nil
				}
				removed++
				logger.L().Warn(context.Background(), "removed a memfile object linked before a reboot whose data may not have reached the disk",
					zap.String("object", path), zap.String("boot_id", mark))
			}

			return nil
		})
		if walkErr != nil {
			errs = append(errs, walkErr)
		}
	}

	return writtenBack, removed, errs
}

func writeBackNow(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	if err := syncFile(f); err != nil {
		return err
	}

	return clearUnsynced(f)
}
