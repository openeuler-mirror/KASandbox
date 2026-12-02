//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/bgwork"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
)

type Cleanup struct {
	cleanup         []func(ctx context.Context) error
	priorityCleanup []func(ctx context.Context) error
	error           error
	once            sync.Once

	hasRun atomic.Bool
	mu     sync.Mutex
	// FC exit gate (E2B_PAUSE_DEFER_FC_EXIT): armed by a stop that does not wait for the FC exit, open once FC has
	// exited and uffd stopped. While armed, cleanups that need FC gone (cgroup, network slot, NBD device) wait for it.
	fcExitArmed atomic.Bool
	fcExitDone  chan struct{}
	fcExitOnce  sync.Once
	// fcExitSandboxID names the sandbox in the gate's warnings; set before the gate is armed, once, by the stop.
	fcExitSandboxID string
}

// The deferred cleanup warns after fcExitGateTimeout and then at intervals doubling up to fcExitGateMaxWarnInterval.
// It never gives up: releasing the slot, tap and NBD device while Firecracker is alive hands them to the next sandbox.
const (
	fcExitGateTimeout         = 30 * time.Second
	fcExitGateMaxWarnInterval = 30 * time.Minute
)

func NewCleanup() *Cleanup {
	return &Cleanup{fcExitDone: make(chan struct{})}
}

func (c *Cleanup) armFCExit(sandboxID string) {
	c.fcExitSandboxID = sandboxID
	c.fcExitArmed.Store(true)
}

func (c *Cleanup) fcExited() {
	c.fcExitOnce.Do(func() { close(c.fcExitDone) })
}

// waitFCExit waits for the FC exit if the gate is armed, warning after fcExitGateTimeout and at doubling intervals.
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

// deferUntilFCExit runs f right away when the gate is not armed, and otherwise in the background after FC exits.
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

// E2B_PAUSE_DEFER_FC_EXIT=1 stops a sandbox without waiting for the Firecracker exit (two RCU expedited grace periods).
// A CNI slot is still torn down at the stop: the container runtime may delete its namespace once the stop returns.
var deferFCExit = os.Getenv("E2B_PAUSE_DEFER_FC_EXIT") == "1"

// stopFC stops FC and reports whether it left the wait for the exit to the background (E2B_PAUSE_DEFER_FC_EXIT). The
// caller then kills no cgroup: it would SIGKILL FC right after the SIGTERM, and removing the cgroup after the exit kills
// what is left. A sandbox without cleanup does not defer.
func (s *Sandbox) stopFC(ctx context.Context) (deferred bool, err error) {
	if !deferFCExit || s.cleanup == nil {
		return false, s.process.Stop(ctx)
	}
	s.cleanup.armFCExit(s.Runtime.SandboxID)
	waitExit, err := s.stopNoWait(ctx)
	go s.finishFCExit(context.WithoutCancel(ctx), waitExit)

	return true, err
}

// finishFCExit waits for FC to exit (nil waitExit: already recorded), stops uffd and then opens the FC exit gate.
func (s *Sandbox) finishFCExit(ctx context.Context, waitExit func() error) {
	defer s.cleanup.fcExited()
	if waitExit != nil {
		if err := waitExit(); err != nil {
			// Usually a thread stuck in D state. Opening the gate now would hand the slot, tap and NBD device to the
			// next sandbox while this Firecracker still holds them.
			logger.L().Warn(ctx, "background wait for fc exit failed, waiting for the process to exit", zap.Error(err), logger.WithSandboxID(s.Runtime.SandboxID))
			<-s.process.Exit().Done()
		}
	}
	if err := s.Resources.memory.Stop(); err != nil {
		logger.L().Warn(ctx, "failed to stop uffd after fc exit", zap.Error(err), logger.WithSandboxID(s.Runtime.SandboxID))
	}
}

// gateRootfsOnFCExit makes the disconnect and return of the rootfs device wait for the FC exit while the gate is armed.
func gateRootfsOnFCExit(p rootfs.Provider, cleanup *Cleanup) {
	if g, ok := p.(interface {
		SetExitWait(wait func(context.Context))
	}); ok {
		g.SetExitWait(cleanup.waitFCExit)
	}
}

// stopNoWait signals the VMM to stop and returns the wait for its exit; nil
// when it has already stopped. A VMM other than Firecracker stops fully here.
func (s *Sandbox) stopNoWait(ctx context.Context) (func() error, error) {
	if p := s.fcProcess(); p != nil {
		return p.StopNoWait(ctx)
	}

	return nil, s.process.Stop(ctx)
}

func (c *Cleanup) AddNoContext(ctx context.Context, f func() error) {
	c.Add(ctx, func(_ context.Context) error { return f() })
}

func (c *Cleanup) Add(ctx context.Context, f func(ctx context.Context) error) {
	if c.hasRun.Load() == true {
		err := f(context.WithoutCancel(ctx))
		if err != nil {
			logger.L().Error(ctx, "failed to run function after cleanup has run", zap.Error(err))
		}

		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.cleanup = append(c.cleanup, f)
}

func (c *Cleanup) AddPriority(ctx context.Context, f func(ctx context.Context) error) {
	if c.hasRun.Load() == true {
		err := f(context.WithoutCancel(ctx))
		if err != nil {
			logger.L().Error(ctx, "failed to run priority function after cleanup has run", zap.Error(err))
		}

		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.priorityCleanup = append(c.priorityCleanup, f)
}

func (c *Cleanup) Run(ctx context.Context) error {
	c.once.Do(func() {
		c.run(context.WithoutCancel(ctx))
	})

	return c.error
}

func (c *Cleanup) run(ctx context.Context) {
	c.hasRun.Store(true)

	c.mu.Lock()
	defer c.mu.Unlock()

	var errs []error

	for _, cleanup := range slices.Backward(c.priorityCleanup) {
		err := cleanup(ctx)
		if err != nil {
			errs = append(errs, err)
		}
	}

	for _, cleanup := range slices.Backward(c.cleanup) {
		err := cleanup(ctx)
		if err != nil {
			errs = append(errs, err)
		}
	}

	c.error = errors.Join(errs...)
}

func cleanupFiles(config cfg.BuilderConfig, files *storage.SandboxFiles) func(context.Context) error {
	return func(context.Context) error {
		var errs []error

		for _, p := range []string{
			files.SandboxFirecrackerSocketPath(),
			files.SandboxUffdSocketPath(),
			files.SandboxCacheRootfsLinkPath(config.StorageConfig),
		} {
			err := os.RemoveAll(p)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to delete '%s': %w", p, err))
			}
		}

		if len(errs) == 0 {
			return nil
		}

		return fmt.Errorf("failed to cleanup files: %w", errors.Join(errs...))
	}
}
