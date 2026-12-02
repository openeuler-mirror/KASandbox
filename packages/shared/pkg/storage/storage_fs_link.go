package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// fsStoreLink links the memfile object to its node-local cache file instead of copying it (E2B_FS_STORE_LINK).
// The source is marked (unsyncedXattr) before the link: a journaling file system commits metadata in order, so an
// object a crash leaves before its write-back still carries the mark, and RecoverLinkedObjects handles it.
var fsStoreLink = os.Getenv("E2B_FS_STORE_LINK") == "1"

// unsyncedXattr marks an object linked before its data was written back; it holds the host's boot ID.
const unsyncedXattr = "user.e2b.unsynced"

var (
	lateSyncSlots = make(chan struct{}, 8)
	lateSyncs     sync.WaitGroup
	// bootIDPath and the functions below are variables for the tests.
	bootIDPath    = "/proc/sys/kernel/random/boot_id"
	syncFile      = func(f *os.File) error { return f.Sync() }
	markUnsynced  = func(f *os.File, bootID string) error { return setUnsyncedXattr(f, bootID) }
	clearUnsynced = removeUnsyncedXattr
	// warnNoBootID and warnNoMark say once why a link writes the data back first, holding up the snapshot.
	warnNoBootID, warnNoMark sync.Once
)

func hostBootID() (string, error) {
	b, err := os.ReadFile(bootIDPath)
	if err != nil {
		return "", fmt.Errorf("read the boot ID: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", fmt.Errorf("%s is empty", bootIDPath)
	}

	return id, nil
}

// storeFileLink links src to dst and returns the size of src; when it returns false the caller copies.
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
	if bootID, err := hostBootID(); err != nil {
		warnNoBootID.Do(func() {
			logger.L().Warn(context.Background(), "linked memfile objects are written back before the link: no boot ID", zap.Error(err))
		})
	} else if err := markUnsynced(f, bootID); err != nil {
		warnNoMark.Do(func() {
			logger.L().Warn(context.Background(), "linked memfile objects are written back before the link: no mark",
				zap.Error(fmt.Errorf("set %s: %w", unsyncedXattr, err)))
		})
	} else {
		late = true
	}
	if !late {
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

func unmarkAndClose(f *os.File, marked bool) {
	if marked {
		_ = clearUnsynced(f)
	}
	f.Close()
}

// lateSyncDelay outlasts the kernel's own write-back of dirty pages by 5 s, so the fsync finds little left and does
// not compete with the snapshots that follow. It follows vm.dirty_expire_centisecs as read at start. A variable for
// the tests.
var lateSyncDelay = dirtyExpire("/proc/sys/vm/dirty_expire_centisecs") + 5*time.Second

// dirtyExpire is the age at which the kernel writes dirty pages back, read from path, or the kernel default of 30 s
// when path cannot be read or holds no positive number.
func dirtyExpire(path string) time.Duration {
	b, err := os.ReadFile(path)
	if err != nil {
		return 30 * time.Second
	}
	cs, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || cs <= 0 {
		return 30 * time.Second
	}

	return time.Duration(cs) * 10 * time.Millisecond
}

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

// writeBackLater writes dst back after lateSyncDelay and removes its mark. It closes f now and reopens dst then, so
// waiting objects hold no descriptor; a failure leaves the mark for the next start.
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

// writeBackObject skips a dst replaced since the link: the new file has a write-back of its own.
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

// WaitLinkWriteBacks writes back the waiting linked objects at once and waits for them or ctx, so a reboot after a
// graceful stop finds no marked objects to remove.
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

// RecoverLinkedObjects writes back and unmarks the memfile objects under roots marked with this boot's ID, and
// removes those marked with another one, whose data may never have reached the disk.
func RecoverLinkedObjects(roots ...string) (writtenBack, removed int, errs []error) {
	bootID, err := hostBootID()
	if err != nil {
		return 0, 0, []error{fmt.Errorf("no boot ID, linked objects not checked: %w", err)}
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

func setUnsyncedXattr(f *os.File, bootID string) error {
	return unix.Fsetxattr(int(f.Fd()), unsyncedXattr, []byte(bootID), 0)
}

func removeUnsyncedXattr(f *os.File) error {
	err := unix.Fremovexattr(int(f.Fd()), unsyncedXattr)
	if errors.Is(err, unix.ENODATA) {
		return nil
	}

	return err
}

// getUnsyncedXattr returns the mark of the file at path, or "" without one or without user xattrs.
func getUnsyncedXattr(path string) (string, error) {
	buf := make([]byte, 128)
	n, err := unix.Lgetxattr(path, unsyncedXattr, buf)
	switch {
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP):
		return "", nil
	case err != nil:
		return "", err
	}

	return string(buf[:n]), nil
}
