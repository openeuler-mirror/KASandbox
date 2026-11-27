package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func TestRestoreSlotLeaveReleasesOnce(t *testing.T) {
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)

	slot := &restoreSlot{sem: sem}
	require.NoError(t, slot.Enter(context.Background()))
	require.False(t, sem.TryAcquire(1), "the slot is held")

	slot.Leave()
	slot.Leave()
	require.True(t, sem.TryAcquire(1), "the slot is back")
	require.False(t, sem.TryAcquire(1), "released once, not twice")
}

func TestRestoreSlotEnterIsNoopWhenHeld(t *testing.T) {
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	require.True(t, sem.TryAcquire(1))

	// The vm scope acquires at the start of the create and hands a held slot on.
	slot := &restoreSlot{sem: sem}
	slot.held.Store(true)
	require.NoError(t, slot.Enter(context.Background()))

	slot.Leave()
	require.True(t, sem.TryAcquire(1))
}

func TestRestoreSlotEnterGivesUp(t *testing.T) {
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	require.True(t, sem.TryAcquire(1))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	slot := &restoreSlot{sem: sem}
	err = slot.Enter(ctx)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))

	slot.Leave()
	require.False(t, sem.TryAcquire(1), "a slot that was never taken is not released")
}

func TestNewInflightCreates(t *testing.T) {
	sem, err := newInflightCreates()
	require.NoError(t, err)
	require.Nil(t, sem, "no cap by default")

	t.Setenv("E2B_MAX_INFLIGHT_CREATES", "3")
	sem, err = newInflightCreates()
	require.NoError(t, err)
	require.True(t, sem.TryAcquire(3))
	require.False(t, sem.TryAcquire(1))

	t.Setenv("E2B_MAX_INFLIGHT_CREATES", "0")
	sem, err = newInflightCreates()
	require.NoError(t, err)
	require.Nil(t, sem, "0 turns the cap off")

	t.Setenv("E2B_MAX_INFLIGHT_CREATES", "51x")
	_, err = newInflightCreates()
	require.ErrorContains(t, err, "invalid E2B_MAX_INFLIGHT_CREATES")
}

func TestAcquireInflightCreateGivesUp(t *testing.T) {
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	s := &Server{inflightCreates: sem}

	release, err := s.acquireInflightCreate(context.Background())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = s.acquireInflightCreate(ctx)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))

	release()
	require.True(t, sem.TryAcquire(1), "the slot is back")
}
