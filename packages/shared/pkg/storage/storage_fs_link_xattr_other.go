//go:build !linux

package storage

import (
	"errors"
	"os"
)

// Without user xattrs the data is written back before the link.
func setUnsyncedXattr(*os.File, string) error { return errors.ErrUnsupported }

func removeUnsyncedXattr(*os.File) error { return nil }

func getUnsyncedXattr(string) (string, error) { return "", nil }
