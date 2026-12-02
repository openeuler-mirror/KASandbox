package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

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

func TestStartSlotRefusalSurvivesTheResumeErrors(t *testing.T) {
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	require.True(t, sem.TryAcquire(1))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	enterErr := (&restoreSlot{sem: sem}).Enter(ctx)
	// As fc.Process.Resume, resumeSandbox and Create wrap it.
	resumeErr := errors.Join(fmt.Errorf("error acquiring restore slot: %w", enterErr), errors.New("stop fc"))
	err = errors.Join(fmt.Errorf("failed to start FC: %w", resumeErr), context.Canceled)
	refusal := startSlotRefusal(err)
	require.Equal(t, codes.ResourceExhausted, status.Code(refusal))
	require.NoError(t, startSlotRefusal(errors.New("failed to start FC: boom")))
	require.NoError(t, startSlotRefusal(status.Error(codes.ResourceExhausted, "storage quota")))
}

//nolint:paralleltest // replaces the package's checkpoint switches
func TestCheckpointSlotAtResumeAdmission(t *testing.T) {
	saved, savedWait := checkpointSlotAtResume, checkpointAdmissionWait
	checkpointSlotAtResume, checkpointAdmissionWait = true, 20*time.Millisecond
	t.Cleanup(func() { checkpointSlotAtResume, checkpointAdmissionWait = saved, savedWait })
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	s := &Server{startingSandboxes: sem}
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
	saved, savedWait := checkpointSlotAtResume, checkpointResumeSlotWait
	checkpointSlotAtResume, checkpointResumeSlotWait = true, 20*time.Millisecond
	t.Cleanup(func() { checkpointSlotAtResume, checkpointResumeSlotWait = saved, savedWait })
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	inflight, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	s := &Server{startingSandboxes: sem, inflightCreates: inflight}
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

func TestEnterBootSlot(t *testing.T) {
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	require.NoError(t, enterBootSlot(context.Background()), "create scope: no gate")
	slot := &restoreSlot{sem: sem}
	require.NoError(t, enterBootSlot(fc.WithRestoreGate(context.Background(), slot)))
	require.False(t, sem.TryAcquire(1), "restore scope: the boot holds the slot")
	slot.Leave()
	slot.Leave() // a no-op: a second release would panic
	require.True(t, sem.TryAcquire(1), "given back when the create returns")
	sem.Release(1)
	// The vm scope takes the slot at the start of the create and hands it on held.
	require.True(t, sem.TryAcquire(1))
	ctx, leave := heldRestoreSlot(context.Background(), sem)
	require.NoError(t, enterBootSlot(ctx), "vm scope: already held, nothing more taken")
	leave()
	require.True(t, sem.TryAcquire(1), "released once")
	require.False(t, sem.TryAcquire(1))
	// No slot within the wait: refused as a full node.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	refused := &restoreSlot{sem: sem}
	err = enterBootSlot(fc.WithRestoreGate(cctx, refused))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	refused.Leave()
	require.False(t, sem.TryAcquire(1), "a slot that was never taken is not released")
}

//nolint:paralleltest // mutates process env
func TestStartSlotWaitFromEnv(t *testing.T) {
	for env, want := range map[string]time.Duration{
		"":      acquireTimeout,
		"15000": 15 * time.Second,
		"0":     acquireTimeout,
		"-5":    acquireTimeout,
		"15s":   acquireTimeout,
	} {
		t.Setenv("E2B_START_SLOT_WAIT_MS", env)
		require.Equal(t, want, startSlotWaitFromEnv(), "E2B_START_SLOT_WAIT_MS=%q", env)
	}
}

//nolint:paralleltest // replaces startSlotWait
func TestCreateSlotsWaitAtMostStartSlotWait(t *testing.T) {
	saved := startSlotWait
	startSlotWait = 200 * time.Millisecond
	t.Cleanup(func() { startSlotWait = saved })
	for _, snapshot := range []bool{false, true} {
		starting, err := utils.NewAdjustableSemaphore(1)
		require.NoError(t, err)
		require.True(t, starting.TryAcquire(1))
		inflight, err := utils.NewAdjustableSemaphore(2)
		require.NoError(t, err)
		s := &Server{startingSandboxes: starting, inflightCreates: inflight}
		start := time.Now()
		_, _, err = s.acquireCreateSlots(context.Background(), snapshot)
		require.Equal(t, codes.ResourceExhausted, status.Code(err), "snapshot=%v", snapshot)
		took := time.Since(start)
		require.GreaterOrEqual(t, took, startSlotWait)
		require.Less(t, took, 5*time.Second)
		require.True(t, inflight.TryAcquire(2), "the in-flight slot was given back")
	}
	starting, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	inflight, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	require.True(t, inflight.TryAcquire(1))
	s := &Server{startingSandboxes: starting, inflightCreates: inflight}
	start := time.Now()
	_, _, err = s.acquireCreateSlots(context.Background(), true)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Less(t, time.Since(start), 5*time.Second)
	require.True(t, starting.TryAcquire(1), "no starting slot was taken")
}
