package server

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// MAX_STARTING_INSTANCES_SCOPE values: how much of a create holds its starting slot.
const (
	startingScopeCreate = "create" // the whole create (default)
	startingScopeVM     = "vm"     // from the start until the VM runs; the envd wait is outside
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
	if err := s.inflightCreates.Acquire(ctx, 1); err != nil {
		telemetry.ReportEvent(ctx, "too many sandboxes in flight on node")

		return nil, status.Errorf(codes.ResourceExhausted, "too many sandboxes starting on this node, please retry")
	}

	return func() { s.inflightCreates.Release(1) }, nil
}

// heldRestoreSlot hands a starting slot already taken to fc.Process.Resume, which gives it back when the VM runs.
func heldRestoreSlot(ctx context.Context, sem *utils.AdjustableSemaphore) (context.Context, func()) {
	slot := &restoreSlot{sem: sem}
	slot.held.Store(true)

	return fc.WithRestoreGate(ctx, slot), slot.Leave
}

// restoreSlot is a starting slot whose scope ends once the VM runs: fc.Process.Resume leaves it once the VM is resumed.
type restoreSlot struct {
	sem  *utils.AdjustableSemaphore
	held atomic.Bool
}

var _ fc.RestoreGate = (*restoreSlot)(nil)

// Leave releases the slot once; later calls are no-ops.
func (r *restoreSlot) Leave() {
	if r.held.CompareAndSwap(true, false) {
		r.sem.Release(1)
	}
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
