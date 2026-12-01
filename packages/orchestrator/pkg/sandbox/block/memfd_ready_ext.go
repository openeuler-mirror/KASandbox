//go:build linux

package block

// Ready reports, without waiting, whether the background copy into the cache
// file is over, so that Wait (and FileSize) would return at once.
func (m *MemfdCache) Ready() bool {
	if m == nil || m.done == nil {
		return true
	}
	select {
	case <-m.done.Done:
		return true
	default:
		return false
	}
}

// Ready is MemfdCache.Ready for a deduplicated export.
func (d *DedupedMemfdCache) Ready() bool {
	if d == nil || d.done == nil {
		return true
	}
	select {
	case <-d.done.Done:
		return true
	default:
		return false
	}
}
