//go:build linux

package optimize

import (
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

// computeCommonPrefetchEntries computes the intersection of multiple prefetch data sets.
// Only pages that appear in ALL runs are included.
// For common pages, it uses the average order and prefers "read" access type if any run differs.
func computeCommonPrefetchEntries(allData []block.PrefetchData) []block.PrefetchBlockEntry {
	if len(allData) == 0 {
		return nil
	}

	var commonEntries []block.PrefetchBlockEntry

	// Use the first run as the base and check against all other runs
	// This is a simple intersection algorithm.
	for idx, entry1 := range allData[0].BlockEntries {
		// Check if this index exists in all other runs
		totalOrder := entry1.Order
		accessType := entry1.AccessType
		allMatch := true

		for i := 1; i < len(allData); i++ {
			entry, exists := allData[i].BlockEntries[idx]
			if !exists {
				allMatch = false

				break
			}
			totalOrder += entry.Order
			// If any access type differs, prefer "read"
			if entry.AccessType != accessType {
				accessType = block.Read
			}
		}

		if !allMatch {
			continue
		}

		// Compute average order across all runs
		avgOrder := totalOrder / uint64(len(allData))

		commonEntries = append(commonEntries, block.PrefetchBlockEntry{
			Index:      idx,
			Order:      avgOrder,
			AccessType: accessType,
		})
	}

	return commonEntries
}

// mergePrefetchEntries computes the union of multiple prefetch data sets.
// A page that appears in ANY run is included. The runs are timing-dependent,
// so a page one run happened not to touch is still likely to be touched by a
// later resume, and a resume that misses a page has to demand-fault it on the
// critical path, which costs far more under concurrent starts than prefetching
// a page that turns out to be unused.
// For each page it uses the average order over the runs that touched it and
// prefers "read" access type if any run differs.
func mergePrefetchEntries(allData []block.PrefetchData) []block.PrefetchBlockEntry {
	if len(allData) == 0 {
		return nil
	}

	type merged struct {
		totalOrder uint64
		runs       uint64
		accessType block.AccessType
	}

	byIndex := make(map[uint64]*merged)
	for _, data := range allData {
		for idx, entry := range data.BlockEntries {
			m, ok := byIndex[idx]
			if !ok {
				byIndex[idx] = &merged{totalOrder: entry.Order, runs: 1, accessType: entry.AccessType}

				continue
			}
			m.totalOrder += entry.Order
			m.runs++
			// If any access type differs, prefer "read"
			if entry.AccessType != m.accessType {
				m.accessType = block.Read
			}
		}
	}

	var entries []block.PrefetchBlockEntry
	for idx, m := range byIndex {
		// Compute average order across the runs that touched the page
		entries = append(entries, block.PrefetchBlockEntry{
			Index:      idx,
			Order:      m.totalOrder / m.runs,
			AccessType: m.accessType,
		})
	}

	return entries
}
