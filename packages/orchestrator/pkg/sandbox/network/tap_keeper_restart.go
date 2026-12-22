//go:build linux

package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// keeperRequestTimeout bounds one request to the tap keeper; a keeper that misses it is killed, as its late reply
// would answer the next request. Opening a tap takes rtnl, which a burst of slot setups can hold for seconds.
var keeperRequestTimeout = 20 * time.Second

// A gone keeper is restarted by the first slot operation after keeperBackoff(failures), reset by keeperStableAfter of
// running. An old keeper's pidfd and socket stay open, as a start racing its exit may still use them.
var (
	keeperRestartBase  = time.Second
	keeperRestartMax   = time.Minute
	keeperStableAfter  = time.Minute
	startTapKeeperFunc = startTapKeeper
)

var keeperRestart struct {
	// helper is the vmm-netns-exec path once StartTapKeeper ran with the switch on; nil means no keeper is ever started.
	helper atomic.Pointer[string]

	mu        sync.Mutex
	fails     int
	retryAt   time.Time
	permanent bool
	startedAt time.Time
}

func keeperBackoff(fails int) time.Duration {
	return min(keeperRestartBase<<min(max(fails-1, 0), 10), keeperRestartMax)
}

func noteKeeperFailureLocked(permanent bool) time.Duration {
	now := time.Now()
	if !keeperRestart.startedAt.IsZero() && now.Sub(keeperRestart.startedAt) >= keeperStableAfter {
		keeperRestart.fails = 0
	}
	keeperRestart.startedAt = time.Time{}
	keeperRestart.fails++
	keeperRestart.permanent = keeperRestart.permanent || permanent
	backoff := keeperBackoff(keeperRestart.fails)
	keeperRestart.retryAt = now.Add(backoff)

	return backoff
}

// keeperStopTimeout bounds how long StopTapKeeper waits for the keeper to exit before it kills it.
var keeperStopTimeout = 2 * time.Second

// keeperStopping is set by StopTapKeeper, so the keeper's exit at shutdown is not reported as a failure.
var keeperStopping atomic.Bool

// StopTapKeeper ends the tap keeper at shutdown, once the network pool released its slots: no keeper is started
// again, its socket is closed, which ends it, and it is waited for at most keeperStopTimeout, then killed. Closing
// its TAP queues takes the keeper a while; it must not outlive the orchestrator.
func StopTapKeeper(ctx context.Context) error {
	keeperStopping.Store(true)
	keeperRestart.helper.Store(nil)
	k := keeper.Load()
	if k == nil || k.exited == nil {
		return nil
	}
	k.alive.Store(false)
	_ = k.conn.Close()
	t := time.NewTimer(keeperStopTimeout)
	defer t.Stop()
	select {
	case <-k.exited:
		return nil
	case <-t.C:
	case <-ctx.Done():
	}
	select {
	case <-k.exited:
		return nil
	default:
	}
	if k.proc != nil {
		_ = k.proc.Kill()
	}
	select {
	case <-k.exited:
	case <-time.After(time.Second):
	}
	logger.L().Warn(ctx, "tap keeper still ran at shutdown, killed it", zap.Duration("timeout", keeperStopTimeout))

	return fmt.Errorf("tap keeper did not exit within %s", keeperStopTimeout)
}

func keeperExited(k *tapKeeper, err error) {
	if keeperStopping.Load() {
		logger.L().Info(context.Background(), "tap keeper exited at shutdown", zap.Error(err))

		return
	}
	keeperRestart.mu.Lock()
	backoff := time.Duration(0)
	if keeper.Load() == k {
		backoff = noteKeeperFailureLocked(false)
	}
	keeperRestart.mu.Unlock()
	logger.L().Error(context.Background(), "tap keeper exited, slots open the tap by name until it is started again",
		zap.Duration("retry_in", backoff), zap.Error(err))
	fallback.Note(context.Background(), "network.tap_keeper", "exited")
}

// restartKeeper starts a keeper in place of old, which is gone or nil, once the backoff has passed; nil until then.
func restartKeeper(old *tapKeeper) *tapKeeper {
	helper := keeperRestart.helper.Load()
	if helper == nil {
		return nil
	}
	keeperRestart.mu.Lock()
	defer keeperRestart.mu.Unlock()
	if k := keeper.Load(); k != nil && k != old && k.alive.Load() {
		return k
	}
	if keeperRestart.permanent || time.Now().Before(keeperRestart.retryAt) {
		return nil
	}
	ctx := context.Background()
	k, permanent, err := startTapKeeperFunc(ctx, *helper)
	if err != nil {
		backoff := noteKeeperFailureLocked(permanent)
		logger.L().Error(ctx, "tap keeper not started, taps are opened by name",
			zap.Bool("tried_again", !permanent), zap.Duration("retry_in", backoff), zap.Error(err))
		fallback.Note(ctx, "network.tap_keeper", "start")

		return nil
	}
	keeperRestart.startedAt = time.Now()
	keeper.Store(k)

	return k
}

// deadline bounds the request about to be made; a test keeper on a blocking socket has none.
func (k *tapKeeper) deadline() {
	_ = k.conn.SetDeadline(time.Now().Add(keeperRequestTimeout))
}

// failed returns the error of a request and kills the keeper when the request timed out. k.mu is held.
func (k *tapKeeper) failed(op string, err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) && k.alive.CompareAndSwap(true, false) {
		logger.L().Error(context.Background(), "tap keeper did not answer, killing it",
			zap.String("op", op), zap.Duration("timeout", keeperRequestTimeout))
		fallback.Note(context.Background(), "network.tap_keeper", "stuck")
		if k.proc != nil {
			_ = k.proc.Kill()
		}
	}

	return fmt.Errorf("tap keeper %s: %w", op, err)
}

// The tap keeper's liveness, with E2B_PAUSE_DEFER_VMM_EXIT on: 1 while it runs.
var _ = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/network").
	Int64ObservableGauge("orchestrator.helper.alive",
		metric.WithDescription("Helper processes that run: helper, and for the spawners also the places"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if keeperRestart.helper.Load() == nil {
				return nil
			}
			var alive int64
			if k := keeper.Load(); k != nil && k.alive.Load() {
				alive = 1
			}
			o.Observe(alive, metric.WithAttributes(attribute.String("helper", "tap_keeper")))

			return nil
		})))
