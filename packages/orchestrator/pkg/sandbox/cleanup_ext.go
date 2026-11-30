//go:build linux

package sandbox

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/bgwork"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
)

// fcExitGateTimeout is how long the deferred cleanup waits for Firecracker to
// exit before it first warns; the interval then doubles up to
// fcExitGateMaxWarnInterval. It never gives up: releasing the slot, tap and
// NBD device while Firecracker is alive would hand them to the next sandbox,
// so a stuck exit keeps them, as the non-deferred stop does.
const (
	fcExitGateTimeout         = 30 * time.Second
	fcExitGateMaxWarnInterval = 30 * time.Minute
)

func (c *Cleanup) armFCExit(sandboxID string) {
	c.fcExitMu.Lock()
	if c.fcExitDone == nil {
		c.fcExitDone = make(chan struct{})
		c.fcExitSandboxID = sandboxID
	}
	c.fcExitMu.Unlock()

	c.fcExitArmed.Store(true)
}

func (c *Cleanup) fcExited() {
	c.fcExitOnce.Do(func() { close(c.fcExitDone) })
}

// waitFCExit returns at once when the gate is not armed; otherwise it waits
// for Firecracker to exit, warning after fcExitGateTimeout and then at
// doubling intervals.
func (c *Cleanup) waitFCExit(ctx context.Context) {
	if !c.fcExitArmed.Load() {
		return
	}

	interval := fcExitGateTimeout
	timer := time.NewTimer(interval)
	defer timer.Stop()

	for waited := interval; ; waited += interval {
		select {
		case <-c.fcExitDone:
			return
		case <-timer.C:
			logger.L().Warn(ctx, "still waiting for fc exit before releasing sandbox resources", logger.WithSandboxID(c.fcExitSandboxID), zap.Duration("waited", waited))
			interval = min(2*interval, fcExitGateMaxWarnInterval)
			timer.Reset(interval)
		}
	}
}

// deferUntilFCExit runs f right away when the gate is not armed; once it is
// armed, f moves to the background and runs after FC exits.
func (c *Cleanup) deferUntilFCExit(ctx context.Context, f func(ctx context.Context) error) error {
	if !c.fcExitArmed.Load() {
		return f(ctx)
	}

	ctx = context.WithoutCancel(ctx)
	done := bgwork.Track(bgwork.DeferredCleanup)
	go func() {
		defer done()
		c.waitFCExit(ctx)

		if err := f(ctx); err != nil {
			logger.L().Warn(ctx, "deferred sandbox cleanup failed", logger.WithSandboxID(c.fcExitSandboxID), zap.Error(err))
		}
	}()

	return nil
}

// traced wraps a cleanup function in a perftrace phase: when the cleanup runs
// within the record of a Pause or Checkpoint, each item's time is recorded
// under the caller's current phase; without a record it does nothing.
func traced(name string, f func(ctx context.Context) error) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		ctx, end := perftrace.Phase(ctx, name)
		defer end()

		return f(ctx)
	}
}

// cleanupExt is embedded in Cleanup.
type cleanupExt struct {
	// FC exit gate (E2B_PAUSE_DEFER_FC_EXIT): a stop that does not wait for the
	// FC exit arms the gate, and it opens once FC has exited and uffd is
	// stopped. While it is armed, cleanups that need FC to let go first
	// (removing the cgroup, returning the network slot, disconnecting and
	// returning the NBD device) move to the background and run once it opens.
	fcExitArmed atomic.Bool
	fcExitMu    sync.Mutex
	fcExitDone  chan struct{}
	fcExitOnce  sync.Once
	// fcExitSandboxID names the sandbox in the gate's warnings. Set with
	// fcExitDone, before the gate is first armed.
	fcExitSandboxID string
}
