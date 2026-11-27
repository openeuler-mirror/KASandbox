package utils

import (
	"os"
	"syscall"
)

func SymlinkForce(oldname, newname string) error {
	// Ignore error if the symlink does not exist. A plain unlink is enough for a
	// symlink; os.Remove would follow a failed unlink (ENOENT included) with an
	// rmdir, taking the parent directory lock a second time.
	_ = syscall.Unlink(newname)

	return os.Symlink(oldname, newname)
}
