//go:build linux

package nbd

import (
	"context"
	"errors"
	"fmt"
	"math"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// SyncDevice only writes the device back, without dropping its cache, for the
// rootfs close under E2B_NBD_SKIP_FLUSHBUF.
func (d *DirectPathMount) SyncDevice(_ context.Context) error {
	if d.deviceFile == nil {
		return errors.New("no NBD device open to flush")
	}

	if err := d.deviceFile.Sync(); err != nil {
		return fmt.Errorf("sync NBD device: %w", err)
	}

	return nil
}

// SendDisconnect asks the kernel to disconnect the device after Quiesce,
// without waiting for the device to be released. The server side no longer
// answers by then, so requests still in flight, such as the readahead of a Firecracker
// that is exiting, would wait for the NBD timeout of about two minutes while
// the exit holds the device; the disconnect fails them at once. The device is
// not handed out again before Teardown: it stays in use while it is open.
func (d *DirectPathMount) SendDisconnect(ctx context.Context) {
	if d.deviceIndex == math.MaxUint32 || d.disconnectSent {
		return
	}
	stopGuard := d.keptServer.guard(quietDisconnectGrace)
	err := disconnectNetlink(d.deviceIndex)
	stopGuard()
	if err != nil {
		logger.L().Warn(ctx, "early NBD disconnect failed, disconnecting in teardown",
			zap.Uint32("device_index", d.deviceIndex), zap.Error(err))
		// Requests sent to a kept server end would otherwise wait for the
		// disconnect in Teardown, which comes after Firecracker exits.
		d.keptServer.close()

		return
	}
	d.disconnectSent = true
}

// directPathMountExt is embedded in DirectPathMount.
type directPathMountExt struct {
	// keptServer holds the server ends Quiesce left open with
	// E2B_NBD_QUIET_DISCONNECT; Teardown closes them after the disconnect.
	keptServer *keptEnds

	// disconnectSent is set by SendDisconnect; Teardown then only waits for
	// the device to be released.
	disconnectSent bool

	// watch disconnects the device early when no handler serves it any more
	// (E2B_NBD_FAIL_FAST); nil when the flag is off or before Open succeeds.
	watch *connWatch
}

// DeviceIndex is the NBD device index of the mount, 0 before it is connected,
// for the logs of the work done on it in the background.
func (d *DirectPathMount) DeviceIndex() uint32 {
	return d.deviceIndex
}
