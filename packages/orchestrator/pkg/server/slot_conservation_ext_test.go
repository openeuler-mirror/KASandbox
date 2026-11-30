//go:build linux

package server

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/service"
	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// Every way a request takes its starting and in-flight slots gives them back
// exactly once, whatever the scope, the switches and the cancellations: a
// slot lost would shrink the node for good, a slot given back twice would
// panic or let more starts run than the limit. Many goroutines take slots in
// random ways on small FIFO semaphores, with random deadlines, and run the
// start the way fc.Process.Resume does (Enter the gate, Leave it once the VM
// runs); at the end every slot is back and nobody counts as waiting.
//
//nolint:paralleltest // replaces package switches and reads the shared waiting counts
func TestSlotsAreConserved(t *testing.T) {
	savedScope, savedAtResume := snapshotSlotScopeVM, checkpointSlotAtResume
	savedWait, savedAdmission, savedResumeWait := startSlotWait, checkpointAdmissionWait, checkpointResumeSlotWait
	t.Cleanup(func() {
		snapshotSlotScopeVM, checkpointSlotAtResume = savedScope, savedAtResume
		startSlotWait, checkpointAdmissionWait, checkpointResumeSlotWait = savedWait, savedAdmission, savedResumeWait
	})
	startSlotWait, checkpointAdmissionWait, checkpointResumeSlotWait = 30*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond

	for _, scope := range []string{startingScopeCreate, startingScopeVM, startingScopeRestore} {
		for _, flags := range []struct{ scopeVM, atResume bool }{{false, false}, {true, false}, {true, true}} {
			snapshotSlotScopeVM, checkpointSlotAtResume = flags.scopeVM, flags.atResume

			starting := utils.Must(utils.NewFIFOAdjustableSemaphore(3))
			inflight := utils.Must(utils.NewFIFOAdjustableSemaphore(4))
			s := &Server{info: &service.ServiceInfo{}, startingSandboxes: starting, inflightCreates: inflight, startingScope: scope}

			var wg sync.WaitGroup
			for g := range 16 {
				wg.Go(func() {
					r := rand.New(rand.NewPCG(uint64(g), 7))
					for range 40 {
						runRandomStart(s, r)
					}
				})
			}
			wg.Wait()

			used, _ := starting.Stats()
			require.Zero(t, used, "starting slots, scope %s %+v", scope, flags)
			used, _ = inflight.Stats()
			require.Zero(t, used, "in-flight slots, scope %s %+v", scope, flags)
			require.Zero(t, startSlotWaiting.Load())
			require.Zero(t, inflightSlotWaiting.Load())
		}
	}
}

// runRandomStart takes the slots of one random request and gives them back as
// the request would.
func runRandomStart(s *Server, r *rand.Rand) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(r.IntN(40))*time.Millisecond)
	defer cancel()
	work := func() { time.Sleep(time.Duration(r.IntN(3)) * time.Millisecond) }

	switch r.IntN(4) {
	case 0, 1: // a create, from a template or a snapshot
		ctx, release, err := s.acquireCreateSlots(ctx, r.IntN(2) == 0)
		if err != nil {
			return
		}
		resumeLikeFirecracker(ctx, r, work)
		release()
	case 2: // a checkpoint: admission, then the resume of the new VM
		ctx, inPlace, release, err := s.checkpointStartSlot(ctx, r.IntN(4) == 0)
		if err != nil {
			return
		}
		if !inPlace && checkpointSlotAtResume {
			var resumeRelease func()
			ctx, resumeRelease, err = s.checkpointResumeSlot(ctx, &orchestrator.SandboxCheckpointRequest{SandboxId: "sbx"})
			if err == nil {
				resumeLikeFirecracker(ctx, r, work)
				resumeRelease()
			}
		} else {
			resumeLikeFirecracker(ctx, r, work)
		}
		release()
	default: // a starting slot taken alone, as the harvest without its own semaphore
		if err := s.waitForAcquire(ctx); err != nil {
			return
		}
		work()
		s.startingSandboxes.Release(1)
	}
}

// resumeLikeFirecracker enters and leaves the restore gate of ctx as
// fc.Process.Resume does; a resume whose Enter fails gives up.
func resumeLikeFirecracker(ctx context.Context, r *rand.Rand, work func()) {
	gate := fc.RestoreGateFrom(ctx)
	if gate == nil {
		work()

		return
	}
	if err := gate.Enter(ctx); err != nil {
		return
	}
	work()
	if r.IntN(2) == 0 {
		gate.Leave() // the VM runs; the envd wait goes on without the slot
	}
	work()
}
