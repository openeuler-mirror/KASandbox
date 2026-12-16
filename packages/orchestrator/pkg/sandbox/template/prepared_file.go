//go:build linux

package template

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

const (
	preparedSnapshotPrefix        = ".stratovirt-snapshot-"
	preparedSnapshotStagingPrefix = ".stratovirt-prepare-"
	preparedSnapshotOwner         = ".owner.lock"
)

// PreparedFile keeps an immutable expanded snapshot for the template lifetime.
// Each restore takes hard links under a read lock, so concurrent restores do
// not serialize or repeatedly unpack the archive, and template eviction cannot
// remove files already linked into active restores. Consumers must only read
// the snapshot or map it privately; never modify or truncate it.
type PreparedFile struct {
	File
	mu             sync.RWMutex
	dir            string
	files          []string // prepared entries, fixed when the cache is published
	owner          *os.File
	preparedClosed bool
	closed         bool
}

type preparedLinkError struct {
	name string
	err  error
}

func linkPreparedFiles(dir string, files []string, target string) *preparedLinkError {
	for _, name := range files {
		source := filepath.Join(dir, name)
		if err := os.Link(source, filepath.Join(target, name)); err != nil {
			return &preparedLinkError{
				name: name,
				err:  fmt.Errorf("link prepared snapshot %s: %w", name, err),
			}
		}
	}

	return nil
}

func (f *PreparedFile) LinkPreparedDir(target string, prepare func(string, string) error) error {
	// Fast path: once prepared, concurrent restores only take a read lock.
	f.mu.RLock()
	if f.closed || f.preparedClosed {
		f.mu.RUnlock()

		return os.ErrClosed
	}
	if f.dir != "" {
		dir := f.dir
		linkErr := linkPreparedFiles(dir, f.files, target)
		f.mu.RUnlock()
		if linkErr == nil {
			return nil
		}

		// A missing source means the cache was damaged externally; drop it so
		// the next restore prepares it again. Target-side errors keep the cache.
		f.mu.Lock()
		err := linkErr.err
		if !f.closed && !f.preparedClosed && f.dir == dir {
			if _, statErr := os.Lstat(filepath.Join(dir, linkErr.name)); statErr != nil {
				err = errors.Join(err, f.resetLocked())
			}
		}
		f.mu.Unlock()

		return err
	}
	f.mu.RUnlock()

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.preparedClosed {
		return os.ErrClosed
	}
	if f.dir == "" {
		// Prepare inside a flock-protected staging directory and rename last
		// so the published cache directory is always complete and read-only.
		staging, err := os.MkdirTemp(filepath.Dir(target), preparedSnapshotStagingPrefix)
		if err != nil {
			return err
		}
		owner, err := os.OpenFile(filepath.Join(staging, preparedSnapshotOwner), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return errors.Join(err, os.RemoveAll(staging))
		}
		defer func() {
			if f.owner != owner {
				_ = owner.Close()
				_ = os.RemoveAll(staging)
			}
		}()
		if err := unix.Flock(int(owner.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return err
		}
		if err := prepare(f.Path(), staging); err != nil {
			return err
		}
		entries, err := os.ReadDir(staging)
		if err != nil {
			return err
		}
		var files []string
		for _, entry := range entries {
			if entry.Name() == preparedSnapshotOwner {
				continue
			}
			if !entry.Type().IsRegular() {
				return fmt.Errorf("non-regular prepared snapshot entry %q", entry.Name())
			}
			if err := os.Chmod(filepath.Join(staging, entry.Name()), 0o400); err != nil {
				return err
			}
			files = append(files, entry.Name())
		}
		dir := filepath.Join(filepath.Dir(target), preparedSnapshotPrefix+strings.TrimPrefix(filepath.Base(staging), preparedSnapshotStagingPrefix))
		if err := os.Rename(staging, dir); err != nil {
			return err
		}
		f.dir = dir
		f.files = files
		f.owner = owner
	}
	if linkErr := linkPreparedFiles(f.dir, f.files, target); linkErr != nil {
		err := linkErr.err
		if _, statErr := os.Lstat(filepath.Join(f.dir, linkErr.name)); statErr != nil {
			err = errors.Join(err, f.resetLocked())
		}

		return err
	}

	return nil
}

// resetLocked drops a damaged cache. Existing restore links remain valid.
func (f *PreparedFile) resetLocked() error {
	var err error
	if f.dir != "" {
		err = os.RemoveAll(f.dir)
		f.dir = ""
	}
	f.files = nil
	if f.owner != nil {
		err = errors.Join(err, f.owner.Close())
		f.owner = nil
	}

	return err
}

// ClosePrepared removes only the expanded snapshot directory without closing
// the underlying snapfile, used during cache shutdown when cached snapfiles
// must remain intact.
func (f *PreparedFile) ClosePrepared() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.preparedClosed = true

	return f.resetLocked()
}

func (f *PreparedFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	f.preparedClosed = true

	return errors.Join(f.resetLocked(), f.File.Close())
}

// cleanupPreparedSnapshots removes abandoned prepared snapshot caches on startup.
// A process exit releases flock even when the normal shutdown callback did not run.
// Existing restore links and VMM mappings remain valid after an orphan is removed.
func cleanupPreparedSnapshots(parent string) error {
	entries, err := os.ReadDir(parent)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var cleanupErr error
	for _, entry := range entries {
		name := entry.Name()
		isStaging := strings.HasPrefix(name, preparedSnapshotStagingPrefix)
		if !entry.IsDir() || (!strings.HasPrefix(name, preparedSnapshotPrefix) && !isStaging) {
			continue
		}
		dir := filepath.Join(parent, name)
		owner, err := os.OpenFile(filepath.Join(dir, preparedSnapshotOwner), os.O_RDWR|unix.O_NOFOLLOW, 0)
		if os.IsNotExist(err) {
			if isStaging {
				// A crash between MkdirTemp and creating .owner.lock leaves an empty staging dir.
				// os.Remove only succeeds if the directory is still empty.
				if rmErr := os.Remove(dir); rmErr != nil && !os.IsNotExist(rmErr) && !errors.Is(rmErr, unix.ENOTEMPTY) {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove empty prepared snapshot staging %s: %w", dir, rmErr))
				}
			}
			continue
		}
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("open prepared snapshot owner %s: %w", dir, err))
			continue
		}
		err = unix.Flock(int(owner.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) {
			_ = owner.Close()
			continue
		}
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("lock prepared snapshot %s: %w", dir, errors.Join(err, owner.Close())))
			continue
		}
		removeErr := os.RemoveAll(dir)
		closeErr := owner.Close()
		if err := errors.Join(removeErr, closeErr); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove prepared snapshot %s: %w", dir, err))
		}
	}

	return cleanupErr
}
