package vmm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// StopProcess terminates a running VMM process with SIGTERM and waits for exit,
// escalating to SIGKILL after 10 seconds. If proc is nil, it resolves exit with
// an error so callers waiting on exit do not block forever.
func StopProcess(ctx context.Context, sandboxID string, proc *os.Process, exit *utils.ErrorOnce) error {
	if proc == nil {
		// No cmd.Wait records the exit of a process that never ran: a stop waiting for Exit would wait forever.
		err := errors.New("vmm process not started")
		exit.SetError(err)

		return err
	}

	pid := proc.Pid

	// Check if the VMM leader has already exited. Descendant cleanup is
	// handled by the sandbox cgroup so Stop never signals a numeric process group.
	select {
	case <-exit.Done():
		logger.L().Info(ctx, "vmm process already exited", logger.WithSandboxID(sandboxID))

		return nil
	default:
	}

	// this function should never fail b/c a previous context was canceled.
	ctx = context.WithoutCancel(ctx)

	// On Linux >= 5.4, Go backs os.Process with pidfd, so Signal is safe against PID reuse.
	err := proc.Signal(syscall.SIGTERM)
	if err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			// Reaped, but Exit may not be set yet: wait for it below.
			logger.L().Info(ctx, "vmm process already exited", logger.WithSandboxID(sandboxID))
		} else {
			logger.L().Warn(ctx, "failed to send SIGTERM to vmm process", zap.Error(err), logger.WithSandboxID(sandboxID))
		}
	}

	termDeadline := time.NewTimer(10 * time.Second)
	defer termDeadline.Stop()

	select {
	case <-exit.Done():
		return nil
	case <-termDeadline.C:
		killErr := proc.Kill()
		if killErr == nil {
			logger.L().Info(ctx, "sent SIGKILL to vmm process because it was not responding to SIGTERM for 10 seconds",
				logger.WithSandboxID(sandboxID),
			)
		}
		if errors.Is(killErr, os.ErrProcessDone) {
			logger.L().Info(ctx, "vmm process already exited", logger.WithSandboxID(sandboxID))

			return nil
		}
		if killErr != nil {
			logger.L().Warn(ctx, "failed to send SIGKILL to vmm process", zap.Error(killErr), logger.WithSandboxID(sandboxID))
		}

		killDeadline := time.NewTimer(time.Second)
		defer killDeadline.Stop()

		select {
		case <-exit.Done():
			return nil
		case <-killDeadline.C:
			return fmt.Errorf("vmm process %d still exists after SIGKILL", pid)
		}
	}
}

// StopProcessNoWait sends SIGTERM and returns stop as the wait for the exit, or
// nil after running stop when there is nothing to wait for.
func StopProcessNoWait(ctx context.Context, proc *os.Process, exit *utils.ErrorOnce, stop func(context.Context) error) (func() error, error) {
	select {
	case <-exit.Done():
		proc = nil
	default:
	}
	if proc == nil {
		return nil, stop(ctx)
	}
	_ = proc.Signal(syscall.SIGTERM) // Stop sends it again and logs a failure

	return func() error { return stop(context.WithoutCancel(ctx)) }, nil
}
