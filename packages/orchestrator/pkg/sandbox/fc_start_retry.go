//go:build linux

package sandbox

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// E2B_FC_START_RETRIES retries a resume whose Firecracker or helper failed by itself before the VM ran: in bursts of
// starts clone() fails now and then, and Firecracker panics or fails the snapshot load when it cannot spawn a thread.
const fcStartRetriesEnv = "E2B_FC_START_RETRIES"

const (
	defaultFCStartRetries = 1
	maxFCStartRetries     = 5
)

var (
	fcStartRetriesValue, fcStartRetriesNote = parseFCStartRetries(os.Getenv(fcStartRetriesEnv))
	badFCStartRetries                       sync.Once
)

// fcStartRetries returns E2B_FC_START_RETRIES, logging once how a value not taken as it stands was read.
func fcStartRetries(ctx context.Context) int {
	if fcStartRetriesNote != "" {
		badFCStartRetries.Do(func() {
			logger.L().Warn(ctx, fcStartRetriesNote,
				zap.String("value", os.Getenv(fcStartRetriesEnv)), zap.Int("retries", fcStartRetriesValue))
		})
	}

	return fcStartRetriesValue
}

// parseFCStartRetries parses E2B_FC_START_RETRIES, with a note to log for a value invalid or above maxFCStartRetries.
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

// retryFCStart runs start again, at most retries more times, while it fails with an fc.StartExitError and ctx is not
// done. start must tear a failed attempt down before it returns, so each attempt acquires its resources anew.
func retryFCStart(
	ctx context.Context,
	sandboxID string,
	retries int,
	start func(ctx context.Context, attempt int) (*Sandbox, error),
) (*Sandbox, error) {
	for attempt := 0; ; attempt++ {
		sbx, err := start(ctx, attempt)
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

// The wait before a retry is random, between half and all of fcStartRetryBackoff doubling up to fcStartRetryBackoffMax,
// so that the starts a burst failed do not retry into the same burst.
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
