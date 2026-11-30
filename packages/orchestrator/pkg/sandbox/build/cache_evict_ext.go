package build

import (
	"os"
	"sync"
)

// uploadPins counts, per diff, the snapshot uploads still reading its cache
// file. Unlike Pin, which a provisional resume sets and lifts once, they nest,
// and they keep the diff from the disk-pressure eviction until the last upload
// ends: an evicted cache file fails the upload for good, and the snapshot that
// the api already counts as paused is lost.
var uploadPins struct {
	mu sync.Mutex
	n  map[DiffStoreKey]int
}

// PinUploads keeps the diffs under keys from the disk-pressure eviction until
// the returned function is called, once.
func PinUploads(keys ...DiffStoreKey) func() {
	uploadPins.mu.Lock()
	if uploadPins.n == nil {
		uploadPins.n = make(map[DiffStoreKey]int)
	}
	for _, k := range keys {
		uploadPins.n[k]++
	}
	uploadPins.mu.Unlock()

	var once sync.Once

	return func() {
		once.Do(func() {
			uploadPins.mu.Lock()
			defer uploadPins.mu.Unlock()
			for _, k := range keys {
				if uploadPins.n[k]--; uploadPins.n[k] <= 0 {
					delete(uploadPins.n, k)
				}
			}
		})
	}
}

func uploadPinned(key DiffStoreKey) bool {
	uploadPins.mu.Lock()
	defer uploadPins.mu.Unlock()

	return uploadPins.n[key] > 0
}

// evictionSkips reports a diff the disk-pressure eviction passes over before
// asking its size: one a snapshot upload still reads (PinUploads), or one whose
// background memory export still writes its cache file. The size of the latter
// would wait for the export, holding up the only eviction goroutine, and it
// holds a snapshot not uploaded yet.
func evictionSkips(key DiffStoreKey, d Diff) bool {
	if uploadPinned(key) {
		return true
	}
	ld, ok := d.(*localDiff)
	if !ok {
		return false
	}
	r, ok := ld.cache.(interface{ Ready() bool })

	return ok && !r.Ready()
}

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
