package ioutils

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// WriteToFileFromReaderNoSync is WriteToFileFromReader without the fsync, for
// files that need not survive a crash (e.g. a node-local cache cleared on start).
func WriteToFileFromReaderNoSync(path string, r io.Reader) (err error) {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)

	return errors.Join(err, f.Close())
}

// WriteToFileFromReaderAtomicallyNoSync is WriteToFileFromReaderAtomically
// without the file and parent-directory fsyncs.
func WriteToFileFromReaderAtomicallyNoSync(path string, r io.Reader) (err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("atomic write target %q is not a regular file", path)
	}

	f, err := os.CreateTemp(filepath.Dir(path), ".atomic-write-*")
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Chmod(info.Mode().Perm())
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		if removeErr := os.Remove(f.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove temporary file: %w", removeErr))
		}
	}

	return err
}
