package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// MAX_STARTING_INSTANCES_SCOPE values: how much of a create holds its starting slot.
const (
	startingScopeCreate  = "create"  // the whole create (default)
	startingScopeVM      = "vm"      // from the start until the VM runs; the envd wait is outside
	startingScopeRestore = "restore" // only from the snapshot load until the VM runs
)

// E2B_SNAPSHOT_SLOT_SCOPE_VM=1 gives the vm scope to resumes from a snapshot and to checkpoints: fc.Process.Resume
// gives the slot back when the VM runs, so the envd wait no longer holds it.
var snapshotSlotScopeVM = os.Getenv("E2B_SNAPSHOT_SLOT_SCOPE_VM") == "1"

// E2B_CHECKPOINT_SLOT_AT_RESUME=1 makes a resume-fresh checkpoint take its starting slot just before resuming the new
// FC, so its pause half, like a pause, holds none and cannot keep other checkpoints from taking their snapshots.
var checkpointSlotAtResume = os.Getenv("E2B_CHECKPOINT_SLOT_AT_RESUME") == "1"

// newInflightCreates returns the cap of E2B_MAX_INFLIGHT_CREATES (nil: none) on creates and resume-fresh checkpoints,
// counted from before the starting slot until they return: once the starting slot is given back before the envd
// wait, the starting slots alone no longer bound how many sandboxes fault in memory and start envd at once.
func newInflightCreates() (*utils.AdjustableSemaphore, error) {
	v := os.Getenv("E2B_MAX_INFLIGHT_CREATES")
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil, fmt.Errorf("invalid E2B_MAX_INFLIGHT_CREATES %q: %w", v, err)
	}
	if n <= 0 {
		return nil, nil
	}

	return utils.NewFIFOAdjustableSemaphore(int64(n))
}

// acquireInflightCreate takes an in-flight create slot, waiting at most
// acquireTimeout, and returns its release function.
func (s *Server) acquireInflightCreate(ctx context.Context) (func(), error) {
	if s.inflightCreates == nil {
		return func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, acquireTimeout)
	defer cancel()
	if err := acquireSlot(ctx, s.inflightCreates, &inflightSlotWaiting); err != nil {
		telemetry.ReportEvent(ctx, "too many sandboxes in flight on node")

		return nil, status.Errorf(codes.ResourceExhausted, "too many sandboxes starting on this node, please retry")
	}

	return func() { s.inflightCreates.Release(1) }, nil
}

// acquireStartSlot takes a starting slot and returns the function that gives it back; with snapshotSlotScopeVM
// fc.Process.Resume gives it back when the VM runs, through the gate the returned ctx carries.
func (s *Server) acquireStartSlot(ctx context.Context) (context.Context, func(), error) {
	err := s.waitForAcquire(ctx)
	if err != nil {
		return ctx, nil, err
	}
	if snapshotSlotScopeVM {
		ctx, leave := heldRestoreSlot(ctx, s.startingSandboxes)

		return ctx, leave, nil
	}

	return ctx, func() { s.startingSandboxes.Release(1) }, nil
}

// heldRestoreSlot hands a starting slot already taken to fc.Process.Resume, which gives it back when the VM runs.
func heldRestoreSlot(ctx context.Context, sem *utils.AdjustableSemaphore) (context.Context, func()) {
	slot := &restoreSlot{sem: sem}
	slot.held.Store(true)

	return fc.WithRestoreGate(ctx, slot), slot.Leave
}

// restoreSlot is a create's starting slot when its scope ends once the VM runs: fc.Process.Resume enters it before
// loading the snapshot (a no-op when already held) and leaves it after the VM is resumed.
type restoreSlot struct {
	sem  *utils.AdjustableSemaphore
	held atomic.Bool
}

var _ fc.RestoreGate = (*restoreSlot)(nil)

func (r *restoreSlot) Enter(ctx context.Context) error {
	if r.held.Load() {
		return nil
	}
	// A slot taken here is a create's restore-scoped one, so it waits as a create does (startSlotWait).
	ctx, cancel := context.WithTimeout(ctx, startSlotWait)
	defer cancel()
	if err := acquireSlot(ctx, r.sem, &startSlotWaiting); err != nil {
		telemetry.ReportEvent(ctx, "too many starting sandboxes on node")

		return errNoStartSlot
	}
	r.held.Store(true)

	return nil
}

// Leave releases the slot once; later calls are no-ops.
func (r *restoreSlot) Leave() {
	if r.held.CompareAndSwap(true, false) {
		r.sem.Release(1)
	}
}

// errNoStartSlot refuses a restore-scoped slot that did not free up within startSlotWait: the api tries another node
// on ResourceExhausted, and takes any other code as a failure of this node.
var errNoStartSlot = status.Error(codes.ResourceExhausted, "too many sandboxes starting on this node, please retry")

// startSlotRefusal returns errNoStartSlot when err carries it: with MAX_STARTING_INSTANCES_SCOPE=restore the slot is
// taken inside fc.Process.Resume, whose errors Create otherwise reports as Internal.
func startSlotRefusal(err error) error {
	if errors.Is(err, errNoStartSlot) {
		return errNoStartSlot
	}

	return nil
}

// enterBootSlot takes the starting slot of a filesystem boot with MAX_STARTING_INSTANCES_SCOPE=restore: it loads no
// snapshot, so it never enters the gate and would start without a slot. The slot is held until Create returns.
func enterBootSlot(ctx context.Context) error {
	gate := fc.RestoreGateFrom(ctx)
	if gate == nil {
		return nil
	}

	return gate.Enter(ctx)
}

// E2B_START_SLOT_WAIT_MS bounds a create's wait for its in-flight and starting slots, so the api can place it on
// another node; the default, acquireTimeout, is as long as the api's own deadline.
var startSlotWait = startSlotWaitFromEnv()

func startSlotWaitFromEnv() time.Duration {
	ms, err := strconv.Atoi(os.Getenv("E2B_START_SLOT_WAIT_MS"))
	if err != nil || ms <= 0 {
		return acquireTimeout
	}

	return time.Duration(ms) * time.Millisecond
}

// Requests waiting for a starting slot and for an in-flight slot, for the start slot gauge.
var (
	startSlotWaiting    atomic.Int64
	inflightSlotWaiting atomic.Int64
	// harvestSlotWaiting: E2B_HARVEST_MAX_CONCURRENT slots, or starting slots without it.
	harvestSlotWaiting atomic.Int64
)

// acquireSlot takes one unit of sem, counting the caller in waiting while it waits.
func acquireSlot(ctx context.Context, sem *utils.AdjustableSemaphore, waiting *atomic.Int64) error {
	if sem.TryAcquire(1) {
		return nil
	}
	waiting.Add(1)
	defer waiting.Add(-1)

	return sem.Acquire(ctx, 1)
}

const startSlotsMetricName = "orchestrator.sandbox.start_slots"

// registerStartSlotGauge reports the held, limit and waiting counts of the starting, in-flight and harvest slots.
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
		// Without its own semaphore (nil) a harvest waits for starting slots; only its waiting is reported here.
		observe(obs, "harvest", harvestSem, &harvestSlotWaiting)

		return nil
	}, gauge)

	return err
}
