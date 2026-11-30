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

// keeperRequestTimeout bounds one request to the tap keeper. The requests went
// without a deadline, all behind one lock, so a keeper that stopped answering
// held every slot recycle and start behind it for good. A keeper that does not
// answer in time is killed: a late reply would otherwise be read as the
// answer to the next request. Opening a tap takes rtnl, which a burst of
// slot setups and exits can hold for seconds, hence the margin.
var keeperRequestTimeout = 20 * time.Second

// A keeper that is gone, or failed to start, is started again by the first
// slot operation after keeperBackoff(failures); until then taps are opened by
// name. One that has run for keeperStableAfter clears its failures. A start
// that fails for good (pidfd_open or pidfd_getfd refused) is not tried again.
// The queues the old keeper held are not taken from the new one: a held
// queue belongs to its keeper (heldTap.owner), and a slot holds a queue of the
// new keeper again when it is recycled. The pidfd and socket of an old keeper
// stay open, as a start racing its exit may still use them.
var (
	keeperRestartBase  = time.Second
	keeperRestartMax   = time.Minute
	keeperStableAfter  = time.Minute
	startTapKeeperFunc = startTapKeeper
)

var keeperRestart struct {
	// helper is the fc-netns-exec path, set once StartTapKeeper ran with the
	// switch on; nil otherwise, and no keeper is ever started.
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

// noteKeeperFailureLocked schedules the next start after a failure.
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

func keeperStartFailed(ctx context.Context, permanent bool, err error) {
	keeperRestart.mu.Lock()
	backoff := noteKeeperFailureLocked(permanent)
	keeperRestart.mu.Unlock()

	logger.L().Error(ctx, "tap keeper not started, taps are opened by name",
		zap.Bool("tried_again", !permanent), zap.Duration("retry_in", backoff), zap.Error(err))
	fallback.Note(ctx, "network.tap_keeper", "start")
}

func keeperExited(k *tapKeeper, err error) {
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

// restartKeeper starts a keeper in place of old, which is gone or nil, once
// the backoff has passed; it returns nil until then.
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
		logger.L().Error(ctx, "tap keeper not started again, taps are opened by name",
			zap.Bool("tried_again", !permanent), zap.Duration("retry_in", backoff), zap.Error(err))
		fallback.Note(ctx, "network.tap_keeper", "start")

		return nil
	}
	keeperRestart.startedAt = time.Now()
	keeper.Store(k)
	logger.L().Warn(ctx, "tap keeper started again")

	return k
}

// deadline bounds the request about to be made; a keeper made by a test on
// a blocking socket has none.
func (k *tapKeeper) deadline() {
	_ = k.conn.SetDeadline(time.Now().Add(keeperRequestTimeout))
}

// failed returns the error of a request; a request that timed out kills the
// keeper. k.mu is held.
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

// The tap keeper's liveness, with E2B_TAP_HOLD on: 1 while it runs.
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
