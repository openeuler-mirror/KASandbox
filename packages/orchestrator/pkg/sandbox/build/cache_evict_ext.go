package build

import "os"

// storeLinkedDiffs is E2B_FS_STORE_LINK, read here as by the storage package:
// a memfile diff stored to the local storage then shares its inode with its
// cache file.
var storeLinkedDiffs = os.Getenv("E2B_FS_STORE_LINK") == "1"

// evictionFreesNothing reports a diff the disk-pressure eviction skips: with
// E2B_FS_STORE_LINK a diff whose deletion frees no block (FileSize 0: its cache
// file is linked from the storage) is passed over for one that does. Evicting
// it would free nothing, keep the usage above the threshold for another round,
// and make the next resume fetch it back as a real copy.
func evictionFreesNothing(size int64) bool {
	return storeLinkedDiffs && size == 0
}
