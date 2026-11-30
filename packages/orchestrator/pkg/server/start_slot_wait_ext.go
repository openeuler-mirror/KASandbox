package server

import (
	"context"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// E2B_START_SLOT_WAIT_MS=N bounds how long a create, from a template or from a
// snapshot, waits for its in-flight slot (E2B_MAX_INFLIGHT_CREATES) and its
// starting slot together before it is refused with ResourceExhausted, so that
// the api places it on another node. Unset, 0, negative or not a number, the
// bound is acquireTimeout, 300 s as upstream: as long as the api's own deadline,
// so a create queued on a saturated node was never moved to another one.
// Checkpoints and the prefetch harvest keep their own bounds.
var startSlotWait = startSlotWaitFromEnv()

func startSlotWaitFromEnv() time.Duration {
	ms, err := strconv.Atoi(os.Getenv("E2B_START_SLOT_WAIT_MS"))
	if err != nil || ms <= 0 {
		return acquireTimeout
	}

	return time.Duration(ms) * time.Millisecond
}

// Requests waiting for a starting slot (MAX_STARTING_INSTANCES_PER_NODE) and
// for an in-flight slot (E2B_MAX_INFLIGHT_CREATES), for the start slot gauge.
var (
	startSlotWaiting    atomic.Int64
	inflightSlotWaiting atomic.Int64
	// harvestSlotWaiting counts the harvests waiting for their slot
	// (E2B_HARVEST_MAX_CONCURRENT, or a starting slot without it).
	harvestSlotWaiting atomic.Int64
)

// acquireSlot takes one unit of sem, counting the caller in waiting while it
// has to wait for one.
func acquireSlot(ctx context.Context, sem *utils.AdjustableSemaphore, waiting *atomic.Int64) error {
	if sem.TryAcquire(1) {
		return nil
	}
	waiting.Add(1)
	defer waiting.Add(-1)

	return sem.Acquire(ctx, 1)
}

const startSlotsMetricName = "orchestrator.sandbox.start_slots"

// registerStartSlotGauge reports, for the starting and the in-flight slots,
// how many are held, the limit and how many requests wait for one. A node
// whose waiting count stays above zero turns creates away after
// E2B_START_SLOT_WAIT_MS.
func registerStartSlotGauge(meter metric.Meter, s *Server) error {
	gauge, err := meter.Int64ObservableGauge(
		startSlotsMetricName,
		metric.WithDescription("Starting and in-flight create slots on the node: held, limit and waiting requests."),
		metric.WithUnit("{slot}"),
	)
	if err != nil {
		return err
	}

	observe := func(obs metric.Observer, slot string, sem *utils.AdjustableSemaphore, waiting *atomic.Int64) {
		state := func(name string, v int64) {
			obs.ObserveInt64(gauge, v, metric.WithAttributes(attribute.String("slot", slot), attribute.String("state", name)))
		}
		if sem != nil {
			used, limit := sem.Stats()
			state("used", used)
			state("limit", limit)
		}
		state("waiting", waiting.Load())
	}

	_, err = meter.RegisterCallback(func(_ context.Context, obs metric.Observer) error {
		observe(obs, "starting", s.startingSandboxes, &startSlotWaiting)
		if s.inflightCreates != nil {
			observe(obs, "inflight", s.inflightCreates, &inflightSlotWaiting)
		}
		// The harvests' own semaphore; without it they wait for starting
		// slots and only their waiting is reported here.
		observe(obs, "harvest", harvestSem, &harvestSlotWaiting)

		return nil
	}, gauge)

	return err
}
