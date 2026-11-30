package storage

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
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
// The source's data is written back before the link. The cache file got its
// full size up front (a truncate, logged at once) and the export writes within
// it into the page cache; a link alone would make the object complete in name
// and size while its data may not be on disk yet, and after a host crash it
// would read as zeros there, without an error. Synced first, a crash leaves no
// object or a whole one, as an interrupted copy leaves none or a short one.
var fsStoreLink = os.Getenv("E2B_FS_STORE_LINK") == "1"

// syncFileData writes the data of the file at path back to disk. A variable
// for the tests.
var syncFileData = func(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	return f.Sync()
}

// storeFileLink links src to dst and returns the size of src; when linked is
// false the caller copies as usual.
func storeFileLink(src, dst string) (int64, bool) {
	if !fsStoreLink || filepath.Base(dst) != MemfileName {
		return 0, false
	}

	info, err := os.Stat(src)
	if err != nil || !info.Mode().IsRegular() {
		fallback.Note(nil, "storage.fs_link", "stat") //nolint:staticcheck // no ctx here

		return 0, false
	}

	if err := syncFileData(src); err != nil {
		fallback.Note(nil, "storage.fs_link", "fsync_"+fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return 0, false
	}

	tmp := fmt.Sprintf("%s.link-%016x", dst, rand.Uint64())
	if err := os.Link(src, tmp); err != nil {
		fallback.Note(nil, "storage.fs_link", "link_"+fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return 0, false
	}

	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		fallback.Note(nil, "storage.fs_link", "rename_"+fallback.Errno(err)) //nolint:staticcheck // no ctx here

		return 0, false
	}

	return info.Size(), true
}
