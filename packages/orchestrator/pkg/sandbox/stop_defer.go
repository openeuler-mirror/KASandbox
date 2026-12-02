//go:build linux

package sandbox

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// E2B_PAUSE_DEFER_FC_EXIT=1 stops a sandbox without waiting for the Firecracker exit (two RCU expedited grace periods).
// A CNI slot is still torn down at the stop: the container runtime may delete its namespace once the stop returns.
var deferFCExit = os.Getenv("E2B_PAUSE_DEFER_FC_EXIT") == "1"

// E2B_PAUSE_DEFER_FC_EXIT_MIN=N defers only when the peak of concurrent pauses within pauseBurstWindow is at least N.
// The peak, not the count at the stop: when the last pauses of a batch stop, the others have long finished.
var deferFCExitMin = func() int64 {
	n, err := strconv.ParseInt(os.Getenv("E2B_PAUSE_DEFER_FC_EXIT_MIN"), 10, 64)
	if err != nil || n < 0 {
		return 0
	}

	return n
}()

// E2B_PAUSE_DEFER_FC_EXIT_AFTER_MS=N defers the rest of the exit wait of a stop that does not defer after N ms.
var deferFCExitAfter = func() time.Duration {
	n, err := strconv.Atoi(os.Getenv("E2B_PAUSE_DEFER_FC_EXIT_AFTER_MS"))
	if err != nil || n <= 0 {
		return 0
	}

	return time.Duration(n) * time.Millisecond
}()

const pauseBurstWindow = 3 * time.Second

var (
	pausesInFlight atomic.Int64
	// pausePeak is the peak of pausesInFlight since pausePeakAt, its refresh or the last start that brought it to
	// deferFCExitMin. Both change together under pausePeakMu, so concurrent starts cannot leave a mismatched pair.
	pausePeakMu sync.Mutex
	pausePeak   int64
	pausePeakAt time.Time
	// pauseBurst, guarded by pausePeakMu, is made by a stop that did not defer and closed and reset to nil by the
	// pause start that brings pausesInFlight to deferFCExitMin.
	pauseBurst chan struct{}
)

func pauseStarted() {
	n := pausesInFlight.Add(1)
	pausePeakMu.Lock()
	defer pausePeakMu.Unlock()
	now := time.Now()
	switch {
	case n >= pausePeak || now.Sub(pausePeakAt) > pauseBurstWindow:
		pausePeak, pausePeakAt = n, now
	case n >= deferFCExitMin:
		// A burst within the window of a higher one restarts the window, or it expires while this burst's stops run
		// and the last of them, with no start left to close pauseBurst, wait for their exit behind the whole burst.
		pausePeakAt = now
	}
	if pauseBurst != nil && n >= deferFCExitMin {
		close(pauseBurst)
		pauseBurst = nil
	}
}

func pauseFinished() {
	pausesInFlight.Add(-1)
}

// fcExitDeferral reports whether a stop defers the wait for the FC exit at once: the pauses in flight, or their peak
// within pauseBurstWindow, reach deferFCExitMin. For a stop that does not, it returns a channel closed at
// deferFCExitMin pauses in flight; both under one hold of pausePeakMu, which a start takes only after counting.
func fcExitDeferral() (deferNow bool, burst <-chan struct{}) {
	if !deferFCExit {
		return false, nil
	}
	pausePeakMu.Lock()
	defer pausePeakMu.Unlock()
	n := pausesInFlight.Load()
	if time.Since(pausePeakAt) <= pauseBurstWindow {
		n = max(n, pausePeak)
	}
	if n >= deferFCExitMin {
		return true, nil
	}
	if pauseBurst == nil {
		pauseBurst = make(chan struct{})
	}

	return false, pauseBurst
}

// stopFC stops FC and reports whether it left the wait for the exit to the background (E2B_PAUSE_DEFER_FC_EXIT), at
// once or when a burst of pauses starts or deferFCExitAfter passes while it waits. The caller then kills no cgroup: it
// would SIGKILL FC right after the SIGTERM, and removing the cgroup after the exit kills what is left. Arming the gate
// after the SIGTERM is enough: the cleanups after the stop are the first to check it. A sandbox without cleanup does
// not defer.
func (s *Sandbox) stopFC(ctx context.Context) (deferred bool, err error) {
	var burst <-chan struct{}
	if s.cleanup != nil {
		var deferNow bool
		if deferNow, burst = fcExitDeferral(); deferNow {
			s.cleanup.armFCExit(s.Runtime.SandboxID)
			waitExit, fcStopErr := s.stopNoWait(ctx)
			go s.finishFCExit(context.WithoutCancel(ctx), waitExit)

			return true, fcStopErr
		}
	}
	if burst == nil {
		return false, s.process.Stop(ctx)
	}
	waitExit, err := s.stopNoWait(ctx)
	if waitExit == nil {
		return false, err
	}
	exited := make(chan error, 1)
	go func() { exited <- waitExit() }()
	if waitErr, done := awaitExitOrDefer(exited, burst, deferFCExitAfter); done {
		return false, errors.Join(err, waitErr)
	}
	s.cleanup.armFCExit(s.Runtime.SandboxID)
	go s.finishFCExit(context.WithoutCancel(ctx), func() error { return <-exited })

	return true, err
}

// awaitExitOrDefer waits for the exit until burst closes or a positive after passes; done reports the exit came first.
func awaitExitOrDefer(exited <-chan error, burst <-chan struct{}, after time.Duration) (waitErr error, done bool) {
	var timeout <-chan time.Time
	if after > 0 {
		t := time.NewTimer(after)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case waitErr = <-exited:
		return waitErr, true
	case <-burst:
	case <-timeout:
	}

	return nil, false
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
	if g, ok := p.(interface{ SetExitWait(func(context.Context)) }); ok {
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
