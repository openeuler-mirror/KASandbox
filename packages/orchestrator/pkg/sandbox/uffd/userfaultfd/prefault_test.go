//go:build linux

package userfaultfd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

//nolint:paralleltest // replaces the package's minorPrefetchSlots
func TestLockForPrefaultReportsABusySandbox(t *testing.T) {
	old := minorPrefetchSlots
	t.Cleanup(func() { minorPrefetchSlots = old })
	minorPrefetchSlots = make(chan struct{}, 1)
	u := &Userfaultfd{shared: &sharedMemory{}}
	u.settleRequests.Lock()
	_, err := u.lockForPrefault(context.Background())
	require.ErrorIs(t, err, ErrPrefaultBusy)
	require.Empty(t, minorPrefetchSlots, "the minor slot is given back")
	u.settleRequests.Unlock()
	unlock, err := u.lockForPrefault(context.Background())
	require.NoError(t, err)
	require.Len(t, minorPrefetchSlots, 1, "held while installing")
	unlock()
	require.Empty(t, minorPrefetchSlots)
	// Every minor slot taken: a cancelled prefault stops waiting.
	minorPrefetchSlots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = u.lockForPrefault(ctx)
	require.ErrorIs(t, err, context.Canceled)
	<-minorPrefetchSlots
}
