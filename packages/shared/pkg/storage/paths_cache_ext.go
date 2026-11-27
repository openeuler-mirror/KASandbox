package storage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// cacheDirsMu keeps Close from removing a build's directories, empty at that
// moment, while Cache is creating an entry in them.
var cacheDirsMu sync.RWMutex

// mkdirCacheDir creates an entry's cache directory. Another process sharing the
// directory may remove the build's empty directories between the steps of
// MkdirAll; it is tried again then.
func mkdirCacheDir(cacheDir string) error {
	cacheDirsMu.RLock()
	defer cacheDirsMu.RUnlock()

	err := os.MkdirAll(cacheDir, os.ModePerm)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist) {
		err = os.MkdirAll(cacheDir, os.ModePerm)
	}

	return err
}

// removeDirs removes the entry's directory, then the build's cache and build
// directories once no other entry is left in them; never the cache root or
// above it.
func (c CachePaths) removeDirs() error {
	if err := os.RemoveAll(c.cacheDir()); err != nil {
		return err
	}

	buildDir := filepath.Join(c.config.TemplateCacheDir, c.BuildID)
	if filepath.Dir(buildDir) != filepath.Clean(c.config.TemplateCacheDir) {
		return nil
	}

	cacheDirsMu.Lock()
	defer cacheDirsMu.Unlock()

	for _, dir := range []string{filepath.Join(buildDir, "cache"), buildDir} {
		err := os.Remove(dir)
		if err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	return nil
}
