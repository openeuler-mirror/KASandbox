package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func TestNewInflightCreates(t *testing.T) {
	t.Parallel()
	sem, err := newInflightCreates(startingScopeCreate)
	require.NoError(t, err)
	require.Nil(t, sem, "no cap in the create scope")
	sem, err = newInflightCreates(startingScopeVM)
	require.NoError(t, err)
	require.True(t, sem.TryAcquire(maxInflightCreates))
	require.False(t, sem.TryAcquire(1))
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

//nolint:paralleltest // replaces checkpointAdmissionWait
func TestCheckpointSlotAtResumeAdmission(t *testing.T) {
	savedWait := checkpointAdmissionWait
	checkpointAdmissionWait = 20 * time.Millisecond
	t.Cleanup(func() { checkpointAdmissionWait = savedWait })
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	s := &Server{startingSandboxes: sem, startingScope: startingScopeVM}
	_, inPlace, release, err := s.checkpointStartSlot(t.Context(), false)
	require.NoError(t, err)
	require.False(t, inPlace)
	require.True(t, sem.TryAcquire(1), "admission gives the slot back at once")
	release()
	// The slot the test now holds makes a full node.
	start := time.Now()
	_, _, _, err = s.checkpointStartSlot(t.Context(), false)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Less(t, time.Since(start), 5*time.Second, "bounded by checkpointAdmissionWait")
	require.NoError(t, checkpointTimeLeft(t.Context()), "no deadline")
	ctx, cancel := context.WithTimeout(t.Context(), 2*checkpointMinTimeLeft)
	defer cancel()
	require.NoError(t, checkpointTimeLeft(ctx))
	short, cancelShort := context.WithTimeout(t.Context(), checkpointMinTimeLeft/2)
	defer cancelShort()
	require.Equal(t, codes.ResourceExhausted, status.Code(checkpointTimeLeft(short)))
}

func TestCheckpointResumeSlotResumesWithoutASlot(t *testing.T) {
	savedWait := checkpointResumeSlotWait
	checkpointResumeSlotWait = 20 * time.Millisecond
	t.Cleanup(func() { checkpointResumeSlotWait = savedWait })
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	inflight, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	s := &Server{startingSandboxes: sem, inflightCreates: inflight, startingScope: startingScopeVM}
	in := &orchestrator.SandboxCheckpointRequest{SandboxId: "sbx"}
	_, release, err := s.checkpointResumeSlot(context.Background(), in)
	require.NoError(t, err)
	require.False(t, sem.TryAcquire(1))
	require.False(t, inflight.TryAcquire(1))
	release()
	require.True(t, sem.TryAcquire(1))
	require.True(t, inflight.TryAcquire(1))
	// Both slots are now taken by the test.
	start := time.Now()
	_, release, err = s.checkpointResumeSlot(context.Background(), in)
	require.NoError(t, err)
	require.Less(t, time.Since(start), 5*time.Second, "bounded by checkpointResumeSlotWait")
	release()
	require.False(t, sem.TryAcquire(1), "a slot it never took is not released")
	require.False(t, inflight.TryAcquire(1))
}

// Both waits end with the caller's deadline, here before acquireTimeout.
func TestCreateSlotsWaitAtMostTheDeadline(t *testing.T) {
	t.Parallel()
	const wait = 200 * time.Millisecond
	for _, snapshot := range []bool{false, true} {
		starting, err := utils.NewAdjustableSemaphore(1)
		require.NoError(t, err)
		require.True(t, starting.TryAcquire(1))
		inflight, err := utils.NewAdjustableSemaphore(2)
		require.NoError(t, err)
		s := &Server{startingSandboxes: starting, inflightCreates: inflight}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		start := time.Now()
		_, _, err = s.acquireCreateSlots(ctx, snapshot)
		cancel()
		require.Equal(t, codes.ResourceExhausted, status.Code(err), "snapshot=%v", snapshot)
		took := time.Since(start)
		require.GreaterOrEqual(t, took, wait)
		require.Less(t, took, 5*time.Second)
		require.True(t, inflight.TryAcquire(2), "the in-flight slot was given back")
	}
	starting, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	inflight, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	require.True(t, inflight.TryAcquire(1))
	s := &Server{startingSandboxes: starting, inflightCreates: inflight}
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	start := time.Now()
	_, _, err = s.acquireCreateSlots(ctx, true)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Less(t, time.Since(start), 5*time.Second)
	require.True(t, starting.TryAcquire(1), "no starting slot was taken")
}
