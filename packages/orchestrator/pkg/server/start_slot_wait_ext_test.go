package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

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
