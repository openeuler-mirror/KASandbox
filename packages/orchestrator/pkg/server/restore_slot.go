package server

import (
	"context"
	"sync/atomic"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/vmm"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// A starting slot (MAX_STARTING_INSTANCES_PER_NODE) is held from the start until the VM runs: Process.Resume gives it back
// then, so the envd wait holds none. A resume-fresh checkpoint takes its slot just before resuming the new FC, so its
// pause half, like a pause, holds none and cannot keep other checkpoints from taking their snapshots.

// The creates, resumes and resume-fresh checkpoints in flight are capped too, counted from before the starting slot
// until they return: the starting slots alone do not bound how many sandboxes fault in memory and start envd at once.
const (
	inflightCreatesPerCPU = 8
	maxInflightCreates    = 512
)

// inflightCreatesLimit is the cap for a process that may use cpus CPUs, never under the starting slots.
func inflightCreatesLimit(startingLimit, cpus int) int64 {
	return int64(max(startingLimit, min(inflightCreatesPerCPU*cpus, maxInflightCreates)))
}

// acquireInflightCreate takes an in-flight create slot, waiting at most
// acquireTimeout, and returns its release function.
func (s *Server) acquireInflightCreate(ctx context.Context) (func(), error) {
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
