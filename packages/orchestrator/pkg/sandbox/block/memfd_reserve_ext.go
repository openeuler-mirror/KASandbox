//go:build linux

package block

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// ErrHugePagesExhausted reports that the node has too few free huge pages to
// reserve a sandbox's guest memory. The orchestrator maps the guest memory
// memfd that Firecracker hands over without MAP_NORESERVE, as upstream does:
// Firecracker maps it with MAP_NORESERVE, so this mapping is what reserves the
// whole guest memory in the huge page pool, and a node without the pages
// refuses the resume up front (the api places it on another node) instead of
// failing a running sandbox's page fault later, once the pool runs out.
var ErrHugePagesExhausted = errors.New("not enough free huge pages to reserve the guest memory")

// hugePagesRefusal marks ENOMEM from mapping a guest memory memfd as
// ErrHugePagesExhausted: for a shared huge page mapping it is the reservation
// that failed.
func hugePagesRefusal(err error) error {
	if errors.Is(err, unix.ENOMEM) {
		return fmt.Errorf("%w: %w", ErrHugePagesExhausted, err)
	}

	return err
}

// HugePagesRefusal is hugePagesRefusal for the other mappings of the guest
// memory memfd (the uffd handler's shared view).
func HugePagesRefusal(err error) error {
	return hugePagesRefusal(err)
}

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
