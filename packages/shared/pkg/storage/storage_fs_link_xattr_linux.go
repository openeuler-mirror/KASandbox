//go:build linux

package storage

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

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

// getUnsyncedXattr returns the mark of the file at path, or "" when it has
// none or its file system keeps no user xattrs.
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
