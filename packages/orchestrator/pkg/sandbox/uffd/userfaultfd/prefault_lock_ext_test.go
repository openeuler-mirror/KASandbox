//go:build linux

package userfaultfd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// setMinorPrefetchSlots replaces the package's minor slots for one test.
func setMinorPrefetchSlots(t *testing.T, n int) {
	t.Helper()

	old := minorPrefetchSlots
	minorPrefetchSlots = nil
	if n > 0 {
		minorPrefetchSlots = make(chan struct{}, n)
	}
	t.Cleanup(func() { minorPrefetchSlots = old })
}

// Holding a node-wide copy slot, a prefault does not queue behind a writer of
// this sandbox's settleRequests; without one it takes the lock as before.
//
//nolint:paralleltest // replaces the package's minorPrefetchSlots
func TestLockForPrefaultReportsABusySandbox(t *testing.T) {
	setMinorPrefetchSlots(t, 0)
	u := &Userfaultfd{}

	u.settleRequests.Lock()
	_, err := u.lockForPrefault(WithNodeSlot(context.Background()))
	require.ErrorIs(t, err, ErrPrefaultBusy)

	got := make(chan func())
	go func() {
		unlock, err := u.lockForPrefault(context.Background())
		if err == nil {
			got <- unlock
		}
	}()
	select {
	case <-got:
		t.Fatal("took the read lock while the writer holds it")
	case <-time.After(20 * time.Millisecond):
	}
	u.settleRequests.Unlock()
	(<-got)()

	unlock, err := u.lockForPrefault(WithNodeSlot(context.Background()))
	require.NoError(t, err)
	unlock()
}

// With shared guest memory the minor slot is never held while the prefault
// waits for a writer, and waiting for a slot ends with ctx.
//
//nolint:paralleltest // replaces the package's minorPrefetchSlots
func TestLockForPrefaultWaitsWithoutTheMinorSlot(t *testing.T) {
	setMinorPrefetchSlots(t, 1)
	u := &Userfaultfd{shared: &sharedMemory{}}

	u.settleRequests.Lock()
	got := make(chan func())
	go func() {
		unlock, err := u.lockForPrefault(context.Background())
		if err == nil {
			got <- unlock
		}
	}()
	require.Eventually(t, func() bool { return len(minorPrefetchSlots) == 0 }, time.Second, time.Millisecond)
	select {
	case <-got:
		t.Fatal("took the read lock while the writer holds it")
	case <-time.After(20 * time.Millisecond):
	}
	require.Empty(t, minorPrefetchSlots, "the wait holds no minor slot")

	u.settleRequests.Unlock()
	unlock := <-got
	require.Len(t, minorPrefetchSlots, 1, "held while installing")
	unlock()
	require.Empty(t, minorPrefetchSlots)

	// Every minor slot taken: a cancelled prefault stops waiting.
	minorPrefetchSlots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := u.lockForPrefault(ctx)
	require.ErrorIs(t, err, context.Canceled)
	<-minorPrefetchSlots
}
