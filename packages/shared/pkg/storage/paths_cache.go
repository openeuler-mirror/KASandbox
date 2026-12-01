package storage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/google/uuid"
)

// cacheDirsMu keeps Close from removing a build's directories, empty at that
// moment, while Cache is creating an entry in them.
var cacheDirsMu sync.RWMutex

type CachePaths struct {
	Paths

	// CacheIdentifier is used to distinguish between each entry in the cache to prevent deleting the cache files when the template cache entry is being closed and a new one is being created.
	CacheIdentifier string

	config Config
}

func (p Paths) Cache(config Config) (CachePaths, error) {
	identifier, err := uuid.NewRandom()
	if err != nil {
		return CachePaths{}, fmt.Errorf("failed to generate identifier: %w", err)
	}

	paths := CachePaths{
		Paths:           p,
		CacheIdentifier: identifier.String(),
		config:          config,
	}

	cacheDir := paths.cacheDir()

	// Another process sharing the directory may remove the build's empty
	// directories between the steps of MkdirAll; it is tried again then.
	cacheDirsMu.RLock()
	err = os.MkdirAll(cacheDir, os.ModePerm)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist) {
		err = os.MkdirAll(cacheDir, os.ModePerm)
	}
	cacheDirsMu.RUnlock()
	if err != nil {
		return CachePaths{}, fmt.Errorf("failed to create cache dir '%s': %w", cacheDir, err)
	}

	return paths, nil
}

func (c CachePaths) CacheSnapfile() string {
	return filepath.Join(c.cacheDir(), SnapfileName)
}

func (c CachePaths) CacheMetadata() string {
	return filepath.Join(c.cacheDir(), MetadataName)
}

func (c CachePaths) cacheDir() string {
	return filepath.Join(c.config.TemplateCacheDir, c.BuildID, "cache", c.CacheIdentifier)
}

// Close removes the entry's directory, then the build's cache and build
// directories once no other entry is left in them; never the cache root or
// above it.
func (c CachePaths) Close() error {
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
