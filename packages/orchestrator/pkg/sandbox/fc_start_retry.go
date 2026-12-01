//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
)

// E2B_FC_START_RETRIES=N retries a sandbox resume as a whole, at most N times,
// when its Firecracker, or the fc-netns-exec helper that execs it, failed by
// itself before the VM ran (fc.StartExitError). In bursts of starts on Kunpeng 950
// clone() now and then fails transiently: Firecracker panics when it cannot
// spawn its API thread, fails the snapshot load when it cannot spawn a vCPU
// thread, and the helper dies before its exec. Default 1; 0, off, false and
// no disable; a larger value counts as maxFCStartRetries; any other value
// keeps the default.
const fcStartRetriesEnv = "E2B_FC_START_RETRIES"

const (
	defaultFCStartRetries = 1
	maxFCStartRetries     = 5
)

var (
	fcStartRetriesValue, fcStartRetriesNote = parseFCStartRetries(os.Getenv(fcStartRetriesEnv))
	badFCStartRetries                       sync.Once
)

// fcStartRetries returns E2B_FC_START_RETRIES, logging once how a value that
// is not taken as it stands was read.
func fcStartRetries(ctx context.Context) int {
	if fcStartRetriesNote != "" {
		badFCStartRetries.Do(func() {
			logger.L().Warn(ctx, fcStartRetriesNote,
				zap.String("value", os.Getenv(fcStartRetriesEnv)), zap.Int("retries", fcStartRetriesValue))
		})
	}

	return fcStartRetriesValue
}

// parseFCStartRetries parses E2B_FC_START_RETRIES. For a value that is not
// taken as it stands, an invalid one or one above maxFCStartRetries, it also
// returns a note to log.
func parseFCStartRetries(v string) (int, string) {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "":
		return defaultFCStartRetries, ""
	case "off", "false", "no":
		return 0, ""
	}

	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return defaultFCStartRetries, "invalid " + fcStartRetriesEnv + ", using the default"
	}
	if n > maxFCStartRetries {
		return maxFCStartRetries, fcStartRetriesEnv + " above the maximum, using the maximum"
	}

	return n, ""
}

// retryFCStart runs start, and runs it again at most retries more times while
// it fails with an fc.StartExitError and ctx is not done. start must have torn
// the failed attempt down through its own cleanup before it returns, so each
// attempt acquires its resources anew; attempt counts from 0. Every such
// failure is logged with the exit reason and the process output, and a retry
// is recorded as a perftrace phase of its own.
func retryFCStart(
	ctx context.Context,
	sandboxID string,
	retries int,
	start func(ctx context.Context, attempt int) (*Sandbox, error),
) (*Sandbox, error) {
	for attempt := 0; ; attempt++ {
		attemptCtx, endAttempt := ctx, func() {}
		if attempt > 0 {
			attemptCtx, endAttempt = perftrace.Phase(ctx, fmt.Sprintf("fc start retry %d", attempt))
		}
		sbx, err := start(attemptCtx, attempt)
		endAttempt()

		var startExit *fc.StartExitError
		if err == nil || !errors.As(err, &startExit) {
			return sbx, err
		}

		retry := attempt < retries && ctx.Err() == nil
		logger.L().Warn(ctx, "firecracker exited by itself during sandbox start",
			logger.WithSandboxID(sandboxID),
			zap.Int("attempt", attempt+1),
			zap.Int("max_attempts", retries+1),
			zap.Bool("retry", retry),
			zap.String("exit_reason", startExit.Reason()),
			zap.String("output_tail", startExit.Output),
			zap.Error(err),
		)
		if !retry || !waitFCStartRetry(ctx, attempt) {
			return sbx, err
		}
	}
}

// The wait before retry attempt+1 of a Firecracker start: fcStartRetryBackoff
// doubling up to fcStartRetryBackoffMax, a random time between half the value
// and the value. The starts that clone() failed come in bursts; retrying them
// all at once ran them into the same burst again.
var (
	fcStartRetryBackoff    = 20 * time.Millisecond
	fcStartRetryBackoffMax = 200 * time.Millisecond
)

// waitFCStartRetry waits before the retry after attempt; false if ctx ended.
func waitFCStartRetry(ctx context.Context, attempt int) bool {
	d := min(fcStartRetryBackoff<<min(attempt, 8), fcStartRetryBackoffMax)
	if d <= 0 {
		return ctx.Err() == nil
	}
	d = d/2 + rand.N(d/2+1)

	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
