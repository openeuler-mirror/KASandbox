//go:build linux

package optimize

import (
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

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
