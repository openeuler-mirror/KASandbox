//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/rootfs"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
)

// E2B_PAUSE_DEFER_FC_EXIT=1 stops a sandbox without waiting for Firecracker to
// exit. The exit waits for two RCU expedited grace periods, for the KVM VM and
// the private mount namespace, which queued up to 0.5-1 s at 100 concurrent
// pauses. The snapshot and the disk are drained and flushed before the stop and
// the export only reads detached caches, so the stop only sends the signal; the
// wait for the exit and the uffd stop move to the background. The NBD device is
// disconnected at once when its teardown runs in the background
// (E2B_NBD_ASYNC_TEARDOWN=1), otherwise after the exit; the cgroup, the network slot and the NBD
// device are released only after the exit opens the gate, so no other sandbox
// gets them while this Firecracker is alive. A slot in an external network
// namespace (CNI) is the exception: it is still torn down at the stop, because
// the container runtime owns that namespace and may delete it as soon as the
// stop returns; Firecracker, already signaled, only loses its tap.
var deferFCExit = os.Getenv("E2B_PAUSE_DEFER_FC_EXIT") == "1"

// E2B_PAUSE_DEFER_FC_EXIT_MIN=N defers only when the peak of concurrent pauses
// (checkpoints included) within the last pauseBurstWindow is at least N. At low
// concurrency FC exits quickly and waiting for it costs almost nothing;
// deferring instead makes the RCU expedited grace period of the exit collide
// with the resume right after it, and 10 concurrent resumes issued with no gap
// got more than 20 ms slower. It looks at the peak rather than the count at the
// moment of the stop: when the last few pauses of a batch stop, the earlier
// ones have long finished, so by the instantaneous count they would not defer
// and would become exactly the tail. The first pauses of a batch have the
// opposite problem: they can get to the stop before the others have started,
// when neither the count nor an expired peak defers them, and then wait for
// their exit behind the deferred exits of the whole batch, about 700 ms at 100
// concurrent pauses. So a stop that does not defer still waits for the exit
// only until N pauses are in flight; then it defers what is left of the wait.
var deferFCExitMin = func() int64 {
	n, err := strconv.ParseInt(os.Getenv("E2B_PAUSE_DEFER_FC_EXIT_MIN"), 10, 64)
	if err != nil || n < 0 {
		return 0
	}

	return n
}()

// E2B_PAUSE_DEFER_FC_EXIT_AFTER_MS=N bounds the wait of a stop that does not
// defer: once it has waited N ms for the exit, it defers the rest of the wait
// like a stop whose burst arrives. An exit that slow is queued behind other
// work, such as the deferred exits of a batch that the burst window missed, and
// waiting for it holds the pause; a quick exit at low concurrency still
// finishes within N ms and is waited for. 0 (the default) waits for the whole
// exit. It needs E2B_PAUSE_DEFER_FC_EXIT=1.
var deferFCExitAfter = func() time.Duration {
	n, err := strconv.Atoi(os.Getenv("E2B_PAUSE_DEFER_FC_EXIT_AFTER_MS"))
	if err != nil || n <= 0 {
		return 0
	}

	return time.Duration(n) * time.Millisecond
}()

const pauseBurstWindow = 3 * time.Second

var (
	// pausesInFlight is the number of Sandbox.Pause calls in progress.
	pausesInFlight atomic.Int64

	// pausePeak is the peak of pausesInFlight since it was last refreshed, and
	// pausePeakAt is the time of that refresh or of the last start that brought
	// pausesInFlight to deferFCExitMin, compared on the monotonic clock
	// so that a step of the wall clock does not move the window. Both are
	// compared and refreshed together under pausePeakMu, so concurrent starts
	// cannot leave a smaller count as the peak or pair the peak with another
	// start's time.
	pausePeakMu sync.Mutex
	pausePeak   int64
	pausePeakAt time.Time

	// pauseBurst is closed, and reset to nil, by the pause start that brings
	// pausesInFlight to deferFCExitMin while a stop that did not defer waits
	// for its exit. It is created by the first such stop and guarded by
	// pausePeakMu.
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
		// A burst that starts within the window of a higher one reaches the
		// threshold on its own, so the window must restart from it. Otherwise
		// it expires while this burst's stops run, and the last of them, with
		// fewer than deferFCExitMin pauses in flight and no start left to
		// close pauseBurst, wait for their exit behind the whole burst.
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

// loadPausePeak returns pausePeak and pausePeakAt as one pair.
func loadPausePeak() (peak int64, at time.Time) {
	pausePeakMu.Lock()
	defer pausePeakMu.Unlock()

	return pausePeak, pausePeakAt
}

func shouldDeferFCExit() bool {
	if !deferFCExit {
		return false
	}

	pausePeakMu.Lock()
	defer pausePeakMu.Unlock()

	return shouldDeferFCExitLocked()
}

// shouldDeferFCExitLocked is shouldDeferFCExit with pausePeakMu held.
func shouldDeferFCExitLocked() bool {
	n := pausesInFlight.Load()
	if time.Since(pausePeakAt) <= pauseBurstWindow {
		n = max(n, pausePeak)
	}

	return n >= deferFCExitMin
}

// fcExitDeferral decides like shouldDeferFCExit whether a stop defers the wait
// for the FC exit. When deferring is on but this stop does not defer, it also
// returns a channel that is closed once deferFCExitMin pauses are in flight,
// so the stop can defer the rest of the wait then. The decision and the
// channel come from one hold of pausePeakMu, and a pause start counts itself
// before it takes the lock, so a start that reaches the threshold either
// makes this stop defer at once or closes the channel it returns.
func fcExitDeferral() (deferNow bool, burst <-chan struct{}) {
	if !deferFCExit {
		return false, nil
	}

	pausePeakMu.Lock()
	defer pausePeakMu.Unlock()

	if shouldDeferFCExitLocked() {
		return true, nil
	}

	if pauseBurst == nil {
		pauseBurst = make(chan struct{})
	}

	return false, pauseBurst
}

func (s *Sandbox) stopDeferringExit(ctx context.Context) error {
	s.cleanup.armFCExit(s.Runtime.SandboxID)

	_, endFcStop := perftrace.Phase(ctx, "fc stop")
	waitExit, fcStopErr := s.stopNoWait(ctx)
	endFcStop()

	// No cgroup kill here: it would SIGKILL Firecracker right after the
	// SIGTERM where Firecracker runs in the sandbox cgroup, and kills nothing
	// where it does not. Removing the cgroup after the exit kills what is left.
	go s.finishFCExit(context.WithoutCancel(ctx), waitExit)

	if fcStopErr != nil {
		return fmt.Errorf("failed to stop FC: %w", fcStopErr)
	}

	return nil
}

// stopFCUntilPauseBurst stops FC and waits for it to exit like Process.Stop,
// unless burst is closed or E2B_PAUSE_DEFER_FC_EXIT_AFTER_MS passes first.
// Then it arms the FC exit gate, leaves the
// rest of the wait and the uffd stop to the background like stopDeferringExit
// and returns deferred. Arming the gate this late is enough: it is first
// checked by the cleanups that run after the stop returns. A nil burst waits
// like Process.Stop.
func (s *Sandbox) stopFCUntilPauseBurst(ctx context.Context, burst <-chan struct{}) (deferred bool, err error) {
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

// awaitExitOrDefer waits for the FC exit on exited until burst is closed or,
// when after is positive, until after has passed. done reports that the exit
// came first, with its error; otherwise the caller defers the rest of the wait.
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

// finishFCExit waits for FC to exit, stops uffd and then opens the FC exit
// gate. A nil waitExit means the exit is already recorded.
func (s *Sandbox) finishFCExit(ctx context.Context, waitExit func() error) {
	defer s.cleanup.fcExited()

	if waitExit != nil {
		if err := waitExit(); err != nil {
			// Usually a thread stuck in D state. Opening the gate now would
			// hand the slot, tap and NBD device to the next sandbox while
			// this Firecracker still holds them, so wait for the real exit.
			logger.L().Warn(ctx, "background wait for fc exit failed, waiting for the process to exit", zap.Error(err), logger.WithSandboxID(s.Runtime.SandboxID))
			<-s.process.Exit().Done()
		}
	}

	if err := s.Resources.memory.Stop(); err != nil {
		logger.L().Warn(ctx, "failed to stop uffd after fc exit", zap.Error(err), logger.WithSandboxID(s.Runtime.SandboxID))
	}
}

// gateRootfsOnFCExit makes the disconnect and return of the rootfs device wait
// for FC to exit (only while the gate is armed).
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
