package server

import (
	"context"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
)

// MAX_STARTING_INSTANCES_SCOPE values: how much of a create holds its starting slot. The vm scope also caps the
// sandboxes in flight (maxInflightCreates) and moves a checkpoint's starting slot to its resume (checkpointSlotAtResume).
const (
	startingScopeCreate = "create" // the whole create (default)
	startingScopeVM     = "vm"     // from the start until the VM runs; the envd wait is outside
)

// E2B_SNAPSHOT_SLOT_SCOPE_VM=1 gives the vm scope to resumes from a snapshot and to checkpoints: Process.Resume
// gives the slot back when the VM runs, so the envd wait no longer holds it.
var snapshotSlotScopeVM = env.SwitchOn("E2B_SNAPSHOT_SLOT_SCOPE_VM")

// checkpointSlotAtResume: in the vm scope a resume-fresh checkpoint takes its starting slot just before resuming the
// new FC, so its pause half, like a pause, holds none and cannot keep other checkpoints from taking their snapshots.
func (s *Server) checkpointSlotAtResume() bool { return s.startingScope == startingScopeVM }

// maxInflightCreates caps, in the vm scope, the creates and resume-fresh checkpoints in flight, counted from before the
// starting slot until they return: once the starting slot is given back before the envd wait, the starting slots alone
// no longer bound how many sandboxes fault in memory and start envd at once.
const maxInflightCreates = 512

// newInflightCreates returns the in-flight cap of the starting scope, nil for none.
func newInflightCreates(scope string) (*utils.AdjustableSemaphore, error) {
	if scope != startingScopeVM {
		return nil, nil
	}

	return utils.NewFIFOAdjustableSemaphore(maxInflightCreates)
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

// heldRestoreSlot hands a starting slot already taken to Process.Resume, which gives it back when the VM runs.
func heldRestoreSlot(ctx context.Context, sem *utils.AdjustableSemaphore) (context.Context, func()) {
	slot := &restoreSlot{sem: sem}
	slot.held.Store(true)

	return vmm.WithRestoreGate(ctx, slot), slot.Leave
}

// restoreSlot is a starting slot whose scope ends once the VM runs: Process.Resume leaves it once the VM is resumed.
type restoreSlot struct {
	sem  *utils.AdjustableSemaphore
	held atomic.Bool
}

var _ vmm.RestoreGate = (*restoreSlot)(nil)

// Leave releases the slot once; later calls are no-ops.
func (r *restoreSlot) Leave() {
	if r.held.CompareAndSwap(true, false) {
		r.sem.Release(1)
	}
}
