//go:build linux

package nbd

import (
	"context"
	"os"
	"sync"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// failFastDeadConn disconnects a device as soon as no handler serves its connections, failing its commands at once.
var failFastDeadConn = os.Getenv("E2B_NBD_FAIL_FAST") == "1"

// connWatch, once armed, calls onDead at most once, when the last handler of a connect attempt stops on its own.
// onDead runs under mu, so after disarm returns it is neither running nor going to run.
type connWatch struct {
	mu      sync.Mutex
	live    int
	armed   bool
	stopped bool
	idx     uint32
	onDead  func(idx uint32)
}

func (w *connWatch) add() {
	w.mu.Lock()
	w.live++
	w.mu.Unlock()
}

// done records that a handler returned; deliberate means the stop was asked for.
func (w *connWatch) done(deliberate bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.live--
	if deliberate {
		w.stopped = true
	}
	w.fireLocked()
}

func (w *connWatch) arm(idx uint32, onDead func(idx uint32)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.armed, w.idx, w.onDead = true, idx, onDead
	w.fireLocked()
}

// disarm ends the watch; the mount calls it before it stops the handlers or gives the device back.
func (w *connWatch) disarm() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
}

func (w *connWatch) fireLocked() {
	if !w.armed || w.stopped || w.live > 0 {
		return
	}
	w.stopped = true
	w.onDead(w.idx)
}

// disconnectDead runs under the watch's lock; Teardown then only waits for the device to be released.
func (d *DirectPathMount) disconnectDead(ctx context.Context, idx uint32) {
	if err := disconnectNetlink(idx); err != nil {
		logger.L().Warn(ctx, "no NBD connection of the device is served, disconnect failed",
			zap.Uint32("device_index", idx), zap.Error(err))
		fallback.Note(ctx, "nbd.fail_fast", "disconnect_failed")

		return
	}
	fallback.Note(ctx, "nbd.fail_fast", "disconnected")
	d.disconnectSent = true
	logger.L().Warn(ctx, "no NBD connection of the device is served, disconnected it",
		zap.Uint32("device_index", idx))
}
