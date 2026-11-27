package storage

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
)

// E2B_FS_STORE_LINK=1 makes StoreFile of the local storage hard-link the
// memory diff of a snapshot (the memfile object) to its source instead of
// copying it, when both sit under one mount. The source is the node-local
// cache file of the diff: once its export has ended nothing writes it again,
// and the cache only ever removes its own name. Both names then share one
// inode and one page cache, so nothing is copied and nothing extra is written
// back. The link is made under a temporary name next to the object and renamed
// over it, so an object that already exists is replaced, never written
// through. Any failure (EXDEV across mounts, for one) falls back to the copy.
var fsStoreLink = os.Getenv("E2B_FS_STORE_LINK") == "1"

// storeFileLink links src to dst and returns the size of src; when linked is
// false the caller copies as usual.
func storeFileLink(src, dst string) (int64, bool) {
	if !fsStoreLink || filepath.Base(dst) != MemfileName {
		return 0, false
	}

	info, err := os.Stat(src)
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}

	tmp := fmt.Sprintf("%s.link-%016x", dst, rand.Uint64())
	if err := os.Link(src, tmp); err != nil {
		return 0, false
	}

	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)

		return 0, false
	}

	return info.Size(), true
}
