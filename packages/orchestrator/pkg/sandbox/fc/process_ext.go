//go:build linux

package fc

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/socket"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
)

// TrackDirtyPages reports whether this VM was started with dirty page tracking
// armed, the precondition of a diff snapshot (see TrackDirtyPagesEnabled).
func (p *Process) TrackDirtyPages() bool {
	return p.client != nil && p.client.trackDirtyPages
}

// ext4NoInitItable is added to the rootfs mount flags. The template rootfs is
// made by mkfs.ext4 and resize2fs on a sparse file, so no block group has its
// inode table marked zeroed and the unused inode table blocks already read as
// zeros. Without the flag the ext4lazyinit thread zeroes them a few seconds into
// every sandbox's guest uptime (the template snapshot is taken before it
// starts); the rootfs drive rejects WRITE_ZEROES, so the guest falls back to
// writing zero pages (8 MiB per 128 MiB block group), which a later pause then
// has to flush.
const ext4NoInitItable = "noinit_itable"

// processExt holds the Process fields this tree adds.
type processExt struct {
	// execCtx kills the process when it ends, as for the exec.Cmd
	execCtx context.Context
	// spawned is set when the fc spawner started cmd (see spawner.go)
	spawned *spawnedCmd
	// startExit is set, before Exit, when the process exits by itself during
	// start; startDone once the start has ended (see finishStart).
	startExit atomic.Pointer[StartExitError]
	startDone atomic.Bool
	// startOutput keeps the tail of the process output during start.
	startOutput outputTail
}

// initExt sets up what NewProcess adds: the context that kills the process and
// dirty page tracking for a Firecracker that supports checkpoints.
func (p *Process) initExt(execCtx context.Context) {
	p.execCtx = execCtx
	p.client.trackDirtyPages = TrackDirtyPagesEnabled(p.Versions.FirecrackerPath(p.config))
}

// startContext returns the context of the start wait in configure. The socket
// wait ignores the caller's deadline and has its own bound, so the context
// carries no deadline: it ends when the caller cancels explicitly or when the
// process exits, which is then noticed at once instead of at the end of that
// bound, also after the caller's deadline has passed. Call the returned stop
// function when the wait is over.
func startContext(ctx context.Context) (context.Context, context.CancelCauseFunc, func() bool) {
	startCtx, cancelStart := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			cancelStart(context.Cause(ctx))
		}
	})

	return startCtx, cancelStart, stop
}

// waitFCSocket waits for the API socket to appear and then to accept
// connections.
func waitFCSocket(ctx context.Context, path string) error {
	if err := socket.Wait(ctx, path); err != nil {
		return err
	}

	return waitSocketAccepting(ctx, path)
}

// endResume ends Resume: a failure before the VM runs is a failed start (see
// finishStart). The restore gate, once entered, is left on return unless the
// start failed with a StartExitError: the start may be retried then, and its
// Enter finds the slot still held; whoever put the gate into ctx leaves it in
// the end.
func (p *Process) endResume(err error, vmRunning bool, leaveGate func()) error {
	err = p.finishStart(err, vmRunning)
	var startExit *StartExitError
	if !errors.As(err, &startExit) {
		leaveGate()
	}

	return err
}

// enterRestoreGate enters the restore gate ctx carries, if any (see
// WithRestoreGate), and returns the function that leaves it. A process that
// cannot enter is stopped.
func (p *Process) enterRestoreGate(ctx context.Context) (func(), error) {
	gate := restoreGateFrom(ctx)
	if gate == nil {
		return func() {}, nil
	}
	_, endGate := perftrace.Phase(ctx, "acquire restore slot")
	err := gate.Enter(ctx)
	endGate()
	if err != nil {
		return func() {}, errors.Join(fmt.Errorf("error acquiring restore slot: %w", err), p.Stop(ctx))
	}

	return gate.Leave, nil
}
