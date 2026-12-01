package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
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

// The refusal of a restore-scoped slot reaches Create through the resume's
// wrapping and must still read as ResourceExhausted, so that the api tries
// another node instead of counting a failure of this one.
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

	// Anything else stays an internal error of the create.
	require.NoError(t, startSlotRefusal(errors.New("failed to start FC: boom")))
	require.NoError(t, startSlotRefusal(status.Error(codes.ResourceExhausted, "storage quota")))
}

// With E2B_CHECKPOINT_SLOT_AT_RESUME a full node still refuses a checkpoint
// before its pause, as ResourceExhausted, and the pause half holds no slot.
func TestCheckpointSlotAtResumeAdmission(t *testing.T) {
	saved := checkpointSlotAtResume
	checkpointSlotAtResume = true
	t.Cleanup(func() { checkpointSlotAtResume = saved })
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	s := &Server{startingSandboxes: sem}

	_, inPlace, release, err := s.checkpointStartSlot(context.Background(), false)
	require.NoError(t, err)
	require.False(t, inPlace)
	require.True(t, sem.TryAcquire(1), "admission gives the slot back at once")
	release()

	// The node is full: refused before anything of the sandbox is touched.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err = s.checkpointStartSlot(ctx, false)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
}

// The admission wait is short, so a full node refuses quickly, and a
// checkpoint whose caller is nearly out of time is refused before it touches
// the sandbox.
//
//nolint:paralleltest // replaces the package's checkpoint switches
func TestCheckpointAdmissionIsShortAndNeedsTimeLeft(t *testing.T) {
	saved, savedWait := checkpointSlotAtResume, checkpointAdmissionWait
	checkpointSlotAtResume, checkpointAdmissionWait = true, 20*time.Millisecond
	t.Cleanup(func() { checkpointSlotAtResume, checkpointAdmissionWait = saved, savedWait })
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)
	require.True(t, sem.TryAcquire(1))
	s := &Server{startingSandboxes: sem}

	start := time.Now()
	_, _, _, err = s.checkpointStartSlot(context.Background(), false)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Less(t, time.Since(start), 5*time.Second, "bounded by checkpointAdmissionWait")

	require.NoError(t, checkpointTimeLeft(context.Background()), "no deadline")
	ctx, cancel := context.WithTimeout(context.Background(), 2*checkpointMinTimeLeft)
	defer cancel()
	require.NoError(t, checkpointTimeLeft(ctx))
	short, cancelShort := context.WithTimeout(context.Background(), checkpointMinTimeLeft/2)
	defer cancelShort()
	require.Equal(t, codes.ResourceExhausted, status.Code(checkpointTimeLeft(short)))
}

// After the snapshot the old sandbox is gone either way: a resume that finds
// no slot within the wait goes ahead without one instead of failing.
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

	// A free slot is held through the resume and given back once.
	_, release, err := s.checkpointResumeSlot(context.Background(), in)
	require.NoError(t, err)
	require.False(t, sem.TryAcquire(1))
	require.False(t, inflight.TryAcquire(1))
	release()
	require.True(t, sem.TryAcquire(1))
	require.True(t, inflight.TryAcquire(1))

	// Both taken by others: no error, and nothing to give back.
	start := time.Now()
	_, release, err = s.checkpointResumeSlot(context.Background(), in)
	require.NoError(t, err)
	require.Less(t, time.Since(start), 5*time.Second, "bounded by checkpointResumeSlotWait")
	release()
	require.False(t, sem.TryAcquire(1), "a slot it never took is not released")
	require.False(t, inflight.TryAcquire(1))
}

// A filesystem boot loads no snapshot, so with the restore scope it takes its
// slot in Create; with a held slot (vm scope) or no gate (create scope) it
// takes nothing more.
func TestEnterBootSlot(t *testing.T) {
	sem, err := utils.NewAdjustableSemaphore(1)
	require.NoError(t, err)

	require.NoError(t, enterBootSlot(context.Background()), "create scope: no gate")

	slot := &restoreSlot{sem: sem}
	require.NoError(t, enterBootSlot(fc.WithRestoreGate(context.Background(), slot)))
	require.False(t, sem.TryAcquire(1), "restore scope: the boot holds the slot")
	slot.Leave()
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
	err = enterBootSlot(fc.WithRestoreGate(cctx, &restoreSlot{sem: sem}))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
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

// A create on a node whose slots stay taken is refused with ResourceExhausted
// once startSlotWait is over, for both slots together, and gives back the
// in-flight slot it already took; while it waits it counts as waiting.
//
//nolint:paralleltest // replaces startSlotWait and reads the shared waiting counts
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

		before := startSlotWaiting.Load()
		done := make(chan error, 1)
		start := time.Now()
		go func() {
			_, _, err := s.acquireCreateSlots(context.Background(), snapshot)
			done <- err
		}()
		require.Eventually(t, func() bool { return startSlotWaiting.Load() > before }, time.Second, 5*time.Millisecond, "counted as waiting")

		err = <-done
		require.Equal(t, codes.ResourceExhausted, status.Code(err), "snapshot=%v", snapshot)
		took := time.Since(start)
		require.GreaterOrEqual(t, took, startSlotWait)
		require.Less(t, took, 5*time.Second)
		require.Equal(t, before, startSlotWaiting.Load(), "no longer waiting")
		require.True(t, inflight.TryAcquire(2), "the in-flight slot was given back")
	}

	// The in-flight wait and the starting wait share one bound.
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

//nolint:paralleltest // reads the shared waiting counts
func TestStartSlotGauge(t *testing.T) {
	starting, err := utils.NewAdjustableSemaphore(4)
	require.NoError(t, err)
	require.True(t, starting.TryAcquire(3))
	inflight, err := utils.NewAdjustableSemaphore(8)
	require.NoError(t, err)
	require.True(t, inflight.TryAcquire(5))

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	require.NoError(t, registerStartSlotGauge(provider.Meter("test"), &Server{startingSandboxes: starting, inflightCreates: inflight}))

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != startSlotsMetricName {
				continue
			}
			for _, dp := range m.Data.(metricdata.Gauge[int64]).DataPoints {
				slot, _ := dp.Attributes.Value("slot")
				state, _ := dp.Attributes.Value("state")
				got[slot.AsString()+"/"+state.AsString()] = dp.Value
			}
		}
	}
	require.Equal(t, int64(3), got["starting/used"])
	require.Equal(t, int64(4), got["starting/limit"])
	require.Equal(t, int64(5), got["inflight/used"])
	require.Equal(t, int64(8), got["inflight/limit"])
	require.Contains(t, got, "starting/waiting")
	require.Contains(t, got, "inflight/waiting")
}
