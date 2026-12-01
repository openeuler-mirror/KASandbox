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
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// MAX_STARTING_INSTANCES_SCOPE values: how much of a new sandbox's create holds
// its MAX_STARTING_INSTANCES_PER_NODE slot.
const (
	startingScopeCreate  = "create"  // the whole create (default)
	startingScopeVM      = "vm"      // from the start until the VM runs; the envd wait is outside
	startingScopeRestore = "restore" // only from the snapshot load until the VM runs
)

// E2B_SNAPSHOT_SLOT_SCOPE_VM=1 makes a resume from a snapshot (Create with a
// snapshot) and Checkpoint also hold the starting slot with the vm scope: once
// taken, the slot is given back by fc.Process.Resume when the VM runs, and the
// envd wait no longer holds it. These two paths used to hold the slot
// throughout; on Kunpeng 950, after a resume the guest faults in 2 MiB huge page
// copies and the envd wait takes 60-70 ms, so at 100 concurrent the next wave
// had to wait for the previous one to finish, envd included.
var snapshotSlotScopeVM = os.Getenv("E2B_SNAPSHOT_SLOT_SCOPE_VM") == "1"

// E2B_CHECKPOINT_SLOT_AT_RESUME=1 makes a resume-fresh checkpoint take its
// starting slot just before resuming the new FC instead of at the beginning.
// Pause takes no slot, and the first half of a checkpoint is exactly a pause;
// the slot used to be held from the pause and snapshot until the resume
// finished, so at 100 concurrent the 64 slots were held by pauses and exports
// and the remaining 36 could not even take their snapshots.
var checkpointSlotAtResume = os.Getenv("E2B_CHECKPOINT_SLOT_AT_RESUME") == "1"

// newInflightCreates returns the cap on creates and on resume-fresh
// checkpoints, counted from before the starting slot until they return; nil
// for no cap. A checkpoint counts with E2B_CHECKPOINT_SLOT_AT_RESUME from its
// resume on, and otherwise with E2B_SNAPSHOT_SLOT_SCOPE_VM as a whole. With
// MAX_STARTING_INSTANCES_SCOPE vm or restore, or E2B_SNAPSHOT_SLOT_SCOPE_VM,
// the starting slot is given back once the VM runs, before the envd wait, so
// the starting slots alone no longer bound how many sandboxes fault in memory
// and start envd at once. There is no cap unless E2B_MAX_INFLIGHT_CREATES sets
// one, so a production node never turns creates away for it; benchmarks set
// it well above the starting slots, so that early return keeps its gain. 0 is
// no cap as well; a value that is not a number is an error rather than no cap.
// Waiting creates are served in order, as for the starting slots.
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

// acquireStartSlot takes a starting slot and returns the function that gives it
// back; with snapshotSlotScopeVM the slot is given back by fc.Process.Resume
// when the VM runs instead, and the returned ctx carries that gate.
func (s *Server) acquireStartSlot(ctx context.Context) (context.Context, func(), error) {
	_, endAcquire := perftrace.Phase(ctx, "acquire starting slot")
	err := s.waitForAcquire(ctx)
	endAcquire()
	if err != nil {
		return ctx, nil, err
	}

	if snapshotSlotScopeVM {
		ctx, leave := heldRestoreSlot(ctx, s.startingSandboxes)

		return ctx, leave, nil
	}

	return ctx, func() { s.startingSandboxes.Release(1) }, nil
}

// heldRestoreSlot hands a starting slot already taken to fc.Process.Resume,
// which gives it back when the VM runs; it returns the ctx carrying the gate
// and the finish function.
func heldRestoreSlot(ctx context.Context, sem *utils.AdjustableSemaphore) (context.Context, func()) {
	slot := &restoreSlot{sem: sem}
	slot.held.Store(true)

	return fc.WithRestoreGate(ctx, slot), slot.Leave
}

// restoreSlot is the starting slot of one create when the scope ends once the
// VM runs: fc.Process.Resume enters it before loading the snapshot (a no-op
// when it is already held) and leaves it after the VM is resumed.
type restoreSlot struct {
	sem  *utils.AdjustableSemaphore
	held atomic.Bool
}

var _ fc.RestoreGate = (*restoreSlot)(nil)

func (r *restoreSlot) Enter(ctx context.Context) error {
	if r.held.Load() {
		return nil
	}

	// It waits as a create does: a slot taken here is a create's restore-scoped
	// one (see startSlotWait).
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

// errNoStartSlot is the refusal of a restore-scoped slot that did not free up
// within startSlotWait. The api tries another node on ResourceExhausted, but
// takes any other code as a failure of this node.
var errNoStartSlot = status.Error(codes.ResourceExhausted, "too many sandboxes starting on this node, please retry")

// startSlotRefusal returns errNoStartSlot when err carries it. With
// MAX_STARTING_INSTANCES_SCOPE=restore the slot is taken inside the resume
// (fc.Process.Resume), whose errors Create otherwise reports as Internal.
func startSlotRefusal(err error) error {
	if errors.Is(err, errNoStartSlot) {
		return errNoStartSlot
	}

	return nil
}

// enterBootSlot takes the starting slot of a filesystem boot with
// MAX_STARTING_INSTANCES_SCOPE=restore. Such a create boots its VM with
// fc.Process.Create, which loads no snapshot and so never enters the gate: it
// would start without a slot at all. The slot is then held until Create
// returns, as with the create scope. With the other scopes the gate is already
// held, or absent, and this does nothing.
func enterBootSlot(ctx context.Context) error {
	gate := fc.RestoreGateFrom(ctx)
	if gate == nil {
		return nil
	}

	return gate.Enter(ctx)
}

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
