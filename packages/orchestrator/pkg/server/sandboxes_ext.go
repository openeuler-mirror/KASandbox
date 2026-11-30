//go:build linux

package server

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
)

// beginPerf starts recording the phase times of one orchestrator request: the
// start is when the gRPC layer began processing the request (see
// perftrace.NewGRPCServerHandler), and the time until the handler is entered is
// recorded as "grpc.server pre-handler".
func beginPerf(ctx context.Context, op, sandboxID string, handlerStart time.Time) (context.Context, *perftrace.Recorder) {
	perfStart, arrived := perftrace.ArrivalTime(ctx)
	if !arrived {
		perfStart = handlerStart
	}
	ctx, perf := perftrace.Begin(ctx, "orchestrator", op, sandboxID, perfStart)
	if arrived {
		perf.AddPhase("grpc.server pre-handler", perfStart, handlerStart)
	}

	return ctx, perf
}

// acquireCreateSlots takes the slots a create holds: an in-flight slot first
// (E2B_MAX_INFLIGHT_CREATES), so that no request holds a starting slot while it
// waits for an in-flight one, then a starting slot whose scope
// MAX_STARTING_INSTANCES_SCOPE and E2B_SNAPSHOT_SLOT_SCOPE_VM set. A scoped slot
// is given back by fc.Process.Resume once the VM runs, through the gate the
// returned ctx carries; the returned function gives back what is still held.
// The waits for both slots together end after startSlotWait.
func (s *Server) acquireCreateSlots(ctx context.Context, snapshot bool) (context.Context, func(), error) {
	waitCtx, cancelWait := context.WithTimeout(ctx, startSlotWait)
	defer cancelWait()

	releaseInflight, err := s.acquireInflightCreate(waitCtx)
	if err != nil {
		return ctx, nil, err
	}
	scoped := func(ctx context.Context, leave func()) (context.Context, func(), error) {
		return ctx, func() { leave(); releaseInflight() }, nil
	}
	whole := func() (context.Context, func(), error) {
		return scoped(ctx, func() { s.startingSandboxes.Release(1) })
	}

	switch {
	case snapshot:
		if err := s.waitForAcquire(waitCtx); err != nil {
			releaseInflight()

			return ctx, nil, err
		}
		if snapshotSlotScopeVM {
			return scoped(heldRestoreSlot(ctx, s.startingSandboxes))
		}

		return whole()
	case s.startingScope == startingScopeRestore:
		// The slot is taken by fc.Process.Resume right before the snapshot load.
		slot := &restoreSlot{sem: s.startingSandboxes}

		return scoped(fc.WithRestoreGate(ctx, slot), slot.Leave)
	default:
		if err := acquireSlot(waitCtx, s.startingSandboxes, &startSlotWaiting); err != nil {
			releaseInflight()
			telemetry.ReportEvent(ctx, "too many starting sandboxes on node")

			return ctx, nil, status.Errorf(codes.ResourceExhausted, "too many sandboxes starting on this node, please retry")
		}
		if s.startingScope == startingScopeVM {
			return scoped(heldRestoreSlot(ctx, s.startingSandboxes))
		}

		return whole()
	}
}

// inheritPrefetchOnPause gives the snapshot of a memory pause the prefetch
// mapping of its parent (E2B_INHERIT_PREFETCH pause/all).
func (s *Server) inheritPrefetchOnPause(ctx context.Context, sbx *sandbox.Sandbox, in *orchestrator.SandboxPauseRequest) {
	if inheritPrefetchFor("pause") && !in.GetFilesystemOnly() {
		s.inheritParentPrefetch(ctx, sbx, in.GetBuildId())
	}
}

// checkpointStartSlot decides whether a checkpoint runs in place and takes its
// starting slot. E2B_INPLACE_CHECKPOINT forces an in-place checkpoint, which
// starts no VM and takes no slot, unless the memory export is deferred. With
// E2B_CHECKPOINT_SLOT_AT_RESUME the resume-fresh flow takes the slot right
// before its resume instead (checkpointResumeSlot). With the slot scoped to the
// VM start, a resume-fresh checkpoint gives it back once the new VM runs; the
// rest counts against the in-flight cap like a create, taken first as there.
func (s *Server) checkpointStartSlot(ctx context.Context, inPlace bool) (context.Context, bool, func(), error) {
	forced := !inPlace && inPlaceCheckpointForced &&
		!s.featureFlags.BoolFlag(ctx, featureflags.DeferMemoryExportFlag)
	if forced {
		return ctx, true, func() {}, nil
	}
	if !inPlace && checkpointSlotAtResume {
		// Admission as before the switch: a node without a free starting
		// slot refuses the checkpoint with ResourceExhausted while the
		// sandbox is still untouched, and the API keeps it running. The slot
		// is given back at once and taken again for the resume
		// (checkpointResumeSlot), so the pause half holds none. The wait is
		// short (checkpointAdmissionWait): the rest of the caller's time is
		// for the checkpoint itself, see checkpointTimeLeft.
		admissionCtx, cancel := context.WithTimeout(ctx, checkpointAdmissionWait)
		defer cancel()
		if err := s.waitForAcquire(admissionCtx); err != nil {
			return ctx, inPlace, nil, err
		}
		s.startingSandboxes.Release(1)

		return ctx, inPlace, func() {}, nil
	}

	releaseInflight := func() {}
	if !inPlace && snapshotSlotScopeVM {
		var err error
		if releaseInflight, err = s.acquireInflightCreate(ctx); err != nil {
			return ctx, inPlace, nil, err
		}
	}
	ctx, release, err := s.acquireStartSlot(ctx)
	if err != nil {
		releaseInflight()

		return ctx, inPlace, nil, err
	}

	return ctx, inPlace, func() { release(); releaseInflight() }, nil
}

// inheritPrefetchOnInPlaceCheckpoint gives the template of a forced in-place
// checkpoint (E2B_INPLACE_CHECKPOINT) the source template's build-time init
// trace (E2B_INHERIT_PREFETCH checkpoint/all): a small cold-start set, not the
// live tracker's history, so launches from the checkpoint prefault what envd
// needs without the over-prefetch. The use_sync_wp in-place path is unchanged.
func (s *Server) inheritPrefetchOnInPlaceCheckpoint(ctx context.Context, sbx *sandbox.Sandbox, in *orchestrator.SandboxCheckpointRequest) {
	if inPlaceCheckpointForced && inheritPrefetchFor("checkpoint") {
		s.inheritParentPrefetch(ctx, sbx, in.GetBuildId())
	}
}

// finishCheckpointContext lets a resume-fresh checkpoint finish even if the
// caller leaves, bounded by requestTimeout. The old sandbox is out of the
// registry then and is stopped when the checkpoint returns, while the API reads
// a cancellation or a deadline as "not checkpointed" and keeps the sandbox
// running; finishing leaves a running sandbox behind, as the in-place
// checkpoint does for its resume.
func finishCheckpointContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
}

// beforeCheckpointResume runs between the snapshot of a resume-fresh checkpoint
// and its resume: it tells the memory export that the resume waits for it
// (checkpointExpediteExport), lets the snapshot inherit the parent's prefetch
// mapping (E2B_INHERIT_PREFETCH checkpoint/all) and starts uploading the data
// objects (E2B_CHECKPOINT_EARLY_UPLOAD). It returns the function that stops the
// upload of a checkpoint that does not finish.
func (s *Server) beforeCheckpointResume(ctx context.Context, sbx *sandbox.Sandbox, res *snapshotResult, in *orchestrator.SandboxCheckpointRequest) func() {
	if checkpointExpediteExport && res.expediteMemoryExport != nil {
		res.expediteMemoryExport()
	}
	if inheritPrefetchFor("checkpoint") {
		s.inheritParentPrefetch(ctx, sbx, in.GetBuildId())
	}

	return s.startCheckpointBodies(ctx, res)
}

// checkpointAdmissionWait bounds the admission wait for a free starting slot of
// a checkpoint with E2B_CHECKPOINT_SLOT_AT_RESUME. A variable for the tests.
var checkpointAdmissionWait = 10 * time.Second

// checkpointMinTimeLeft is the least time the caller must still have when a
// resume-fresh checkpoint starts replacing the sandbox.
const checkpointMinTimeLeft = 60 * time.Second

// checkpointTimeLeft refuses, as ResourceExhausted, a resume-fresh checkpoint
// whose caller has less than checkpointMinTimeLeft left. From MarkStopping on
// the checkpoint goes on without the caller (finishCheckpointContext), while
// the api, past its own deadline, restores the sandbox to Running: the old
// sandbox would be gone from the node and the resumed one unknown to the api,
// and the user's sandbox lost. The api keeps the sandbox running on
// ResourceExhausted.
func checkpointTimeLeft(ctx context.Context) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil
	}
	if left := time.Until(deadline); left < checkpointMinTimeLeft {
		return status.Errorf(codes.ResourceExhausted, "only %s left to checkpoint the sandbox, please retry", left.Round(time.Second))
	}

	return nil
}

// checkpointResumeSlotWait bounds the wait for the slots of a checkpoint's
// resume, so that the rest of the checkpoint's budget (requestTimeout from the
// snapshot on) is left to the resume itself. A variable for the tests.
var checkpointResumeSlotWait = 60 * time.Second

// checkpointResumeSlot takes, with E2B_CHECKPOINT_SLOT_AT_RESUME, the slots of
// the resume of a resume-fresh checkpoint: an in-flight slot as a create does,
// then a starting slot. The old sandbox is already snapshotted and being
// stopped, so failing here would lose the user's sandbox: when a slot does not
// free up within checkpointResumeSlotWait, the resume goes ahead without it.
// One start more than the limit for a while is the lesser harm.
func (s *Server) checkpointResumeSlot(ctx context.Context, in *orchestrator.SandboxCheckpointRequest) (context.Context, func(), error) {
	if !checkpointSlotAtResume {
		return ctx, func() {}, nil
	}
	_, endAcquire := perftrace.Phase(ctx, "acquire starting slot")
	defer endAcquire()

	waitCtx, cancel := context.WithTimeout(ctx, checkpointResumeSlotWait)
	defer cancel()

	releaseInflight, err := s.acquireInflightCreate(waitCtx)
	if err != nil {
		telemetry.ReportCriticalError(ctx, "no in-flight slot after checkpoint snapshot, resuming without one", err, telemetry.WithSandboxID(in.GetSandboxId()))
		fallback.Note(ctx, "server.checkpoint_slot", "inflight")
		releaseInflight = func() {}
	}
	if err := s.waitForAcquire(waitCtx); err != nil {
		telemetry.ReportCriticalError(ctx, "no starting slot after checkpoint snapshot, resuming without one", err, telemetry.WithSandboxID(in.GetSandboxId()))
		fallback.Note(ctx, "server.checkpoint_slot", "starting")

		return ctx, releaseInflight, nil
	}
	if snapshotSlotScopeVM {
		ctx, leave := heldRestoreSlot(ctx, s.startingSandboxes)

		return ctx, func() { leave(); releaseInflight() }, nil
	}

	return ctx, func() { s.startingSandboxes.Release(1); releaseInflight() }, nil
}
