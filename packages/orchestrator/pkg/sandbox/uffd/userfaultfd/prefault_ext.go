//go:build linux

package userfaultfd

import (
	"context"
	"fmt"
	"os"
	"strconv"
)

// minorPrefetchSlots bounds, across all sandboxes, the prefaults that write
// into the shared guest memory, when E2B_MINOR_PREFETCH_MAX is set. Each such
// prefault clears a huge page and copies it in user space, so a burst of
// starts can fill the memory bandwidth and slow the demand faults the guests
// wait on. Demand faults are not bounded.
var minorPrefetchSlots = func() chan struct{} {
	n, err := strconv.Atoi(os.Getenv("E2B_MINOR_PREFETCH_MAX"))
	if err != nil || n <= 0 {
		return nil
	}

	return make(chan struct{}, n)
}()

// Slice hands the page bytes over as-is, so prefaults skip the scratch copy.
func (d directDataSource) Slice(_ context.Context, _, length int64) ([]byte, error) {
	if int64(len(d.data)) < length {
		return nil, fmt.Errorf("short page data: got %d, want %d", len(d.data), length)
	}

	return d.data[:length], nil
}
