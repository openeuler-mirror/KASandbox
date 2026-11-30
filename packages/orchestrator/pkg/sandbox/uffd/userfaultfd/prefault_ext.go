//go:build linux

package userfaultfd

import (
	"context"
	"errors"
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

// ErrPrefaultBusy reports a prefault not tried because a writer holds or waits
// for this sandbox's settleRequests (a REMOVE batch, an export, Close) while
// the caller holds a node-wide prefetch slot (WithNodeSlot). Waiting for the
// lock there would keep the slot from every other sandbox for as long as this
// one's readers and writer take, seconds behind a slow demand-fault read.
// Nothing was installed: the caller gives its slot back, waits with
// WaitSettled and tries the page again.
var ErrPrefaultBusy = errors.New("prefault deferred: sandbox memory is being settled")

type nodeSlotKey struct{}

// WithNodeSlot marks ctx as holding a node-wide prefetch slot
// (E2B_UFFD_PREFETCH_COPIERS): a prefault under it does not wait for a busy
// settleRequests but returns ErrPrefaultBusy.
func WithNodeSlot(ctx context.Context) context.Context {
	return context.WithValue(ctx, nodeSlotKey{}, true)
}

func holdsNodeSlot(ctx context.Context) bool {
	held, _ := ctx.Value(nodeSlotKey{}).(bool)

	return held
}

// lockForPrefault takes what a prefault holds while it installs a page: a
// minor slot for shared guest memory (E2B_MINOR_PREFETCH_MAX), then the read
// side of settleRequests, and returns the function that gives both back. The
// slot comes first so that a waiting prefault does not hold off Close, and is
// waited for only as long as ctx lasts. Holding a node-wide slot, its own or
// the caller's, it does not wait for a lock that a writer holds or wants: it
// gives its own slot back and waits for the writer without it, or returns
// ErrPrefaultBusy for the caller to do the same. Without either slot it takes
// the lock as before.
func (u *Userfaultfd) lockForPrefault(ctx context.Context) (func(), error) {
	minor := u.shared != nil && minorPrefetchSlots != nil
	if !minor && !holdsNodeSlot(ctx) {
		u.settleRequests.RLock()

		return u.settleRequests.RUnlock, nil
	}

	for {
		if minor {
			select {
			case minorPrefetchSlots <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if u.settleRequests.TryRLock() {
			return func() {
				u.settleRequests.RUnlock()
				if minor {
					<-minorPrefetchSlots
				}
			}, nil
		}
		if minor {
			<-minorPrefetchSlots
		}
		if holdsNodeSlot(ctx) {
			return nil, ErrPrefaultBusy
		}
		u.WaitSettled()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
}

// WaitSettled returns once no writer holds or waits for settleRequests,
// holding nothing afterwards.
func (u *Userfaultfd) WaitSettled() {
	u.settleRequests.RLock()
	u.settleRequests.RUnlock()
}

// Slice hands the page bytes over as-is, so prefaults skip the scratch copy.
func (d directDataSource) Slice(_ context.Context, _, length int64) ([]byte, error) {
	if int64(len(d.data)) < length {
		return nil, fmt.Errorf("short page data: got %d, want %d", len(d.data), length)
	}

	return d.data[:length], nil
}
