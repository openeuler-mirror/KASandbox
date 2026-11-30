//go:build linux

package rootfs

import (
	"context"
	"fmt"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/bgwork"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/nbd"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"go.uber.org/zap"
)

// SetExitWait sets the FC exit gate to wait for before the device is
// disconnected and returned.
func (o *NBDProvider) SetExitWait(wait func(context.Context)) {
	o.exitWait = wait
}

func (o *NBDProvider) waitFCExit(ctx context.Context) {
	if o.exitWait != nil {
		o.exitWait(ctx)
	}
}

// rejectUnflushed refuses to export a cache whose device could not be flushed
// to it: the cache lacks writes the guest was told had completed, so a diff of
// it would be a rootfs that silently lost them.
func rejectUnflushed(ctx context.Context, cache *block.Cache, flushErr error) error {
	if flushErr == nil {
		return nil
	}
	if closeErr := cache.Close(); closeErr != nil {
		logger.L().Warn(ctx, "error closing cache", zap.Error(closeErr))
	}

	return fmt.Errorf("rootfs not flushed, not exporting it: %w", flushErr)
}

// closeSync flushes the device for Close. With the background teardown and
// E2B_NBD_SKIP_FLUSHBUF it only fsyncs, without BLKFLSBUF. It waits for Open
// first, as o.sync does through Path: Quiesce and the background teardown read
// the device fields Open writes, so a close that ran alongside Open could tear
// the device down twice, and one that ran before Open had finished would leave
// the device Open then connects in use for good.
func (o *NBDProvider) closeSync(ctx context.Context, async bool) error {
	if !async || !nbd.SkipFlushBuf() {
		return o.sync(ctx)
	}
	if _, err := o.Path(); err != nil {
		return err
	}

	return o.mnt.SyncDevice(ctx)
}

// closeMount closes the mount for Close. With the background teardown
// (E2B_NBD_ASYNC_TEARDOWN) the export only depends on the detached cache: go
// on once the device is quiesced; teardownLater disconnects and returns the
// device.
func (o *NBDProvider) closeMount(ctx context.Context, async bool) error {
	if async {
		return o.mnt.Quiesce(ctx)
	}
	o.waitFCExit(ctx)

	return o.mnt.Close(ctx)
}

// teardownLater disconnects and returns the device in the background after a
// closeMount with async.
func (o *NBDProvider) teardownLater(ctx context.Context, async bool) {
	if !async {
		return
	}
	done := bgwork.Track(bgwork.NBDTeardown)
	go func() {
		defer done()
		ctx := context.WithoutCancel(ctx)
		o.mnt.SendDisconnect(ctx)
		o.waitFCExit(ctx)
		if err := o.mnt.Teardown(ctx); err != nil {
			logger.L().Warn(ctx, "background nbd teardown failed", zap.Uint32("device_index", o.mnt.DeviceIndex()), zap.Error(err))
		}
	}()
}
