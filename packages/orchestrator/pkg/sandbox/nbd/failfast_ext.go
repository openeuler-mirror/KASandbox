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

// failFastDeadConn makes a mount disconnect its device as soon as no handler
// serves any of its connections any more, instead of leaving the commands in
// flight to the kernel's I/O timeout. Off by default; E2B_NBD_FAIL_FAST=1
// turns it on.
//
// A handler stops on its own when the kernel shuts its end of the socket,
// which the kernel does when it gives the connection up, for instance after a
// "Double reply on req" (a reply whose handle matches no request in flight).
// With every connection gone no command can be answered: with one connection
// per device (the default) there is no other socket to requeue them on, so
// each fails with EIO after ioTimeout, and a sync waiting on them, such as the
// rootfs close of a sandbox being removed, holds the device and its pool slot
// that long. The disconnect fails them at once, with the same error.
var failFastDeadConn = os.Getenv("E2B_NBD_FAIL_FAST") == "1"

// connWatch counts the running handlers of one connect attempt. Once armed it
// calls onDead, at most once, when the last of them stops on its own. A stop
// the mount asked for (its context canceled, or a disconnect command from the
// kernel, which follows a disconnect request) or a disarm ends the watch.
// onDead runs under the watch's lock, so after disarm returns it is neither
// running nor going to run.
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

// arm starts watching the connected device idx; it fires at once if every
// handler has already stopped on its own.
func (w *connWatch) arm(idx uint32, onDead func(idx uint32)) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.armed, w.idx, w.onDead = true, idx, onDead
	w.fireLocked()
}

// disarm ends the watch; the mount calls it before it stops the handlers or
// gives the device back. A nil watch is a no-op.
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

// disconnectDead disconnects a device no handler serves any more, so its
// commands fail now instead of after ioTimeout. It runs under the watch's
// lock; Teardown then only waits for the device to be released.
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
