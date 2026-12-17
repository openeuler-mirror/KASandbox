package nbd

import (
	"context"
	"time"

	"github.com/Merovius/nbd/nbdnl"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// Allocator chooses the NBD device for a mount and releases it afterwards.
//
// There are two implementations:
//   - *DevicePool (original shape: systemd and k8s): the process picks a slot
//     inside its NBD_BLOCK_SIZE lease;
//   - *IndexAnyAllocator (agentpod shape): the kernel picks a free device and the
//     connection is tagged with a backend identifier.
type Allocator interface {
	GetDevice(ctx context.Context) (DeviceSlot, error)
	ReleaseDevice(ctx context.Context, idx DeviceSlot, opts ...ReleaseOption) error
}

var (
	_ Allocator = (*DevicePool)(nil)
	_ Allocator = (*IndexAnyAllocator)(nil)
)

const indexAnyReleasePollInterval = 100 * time.Millisecond

// IndexAnyAllocator lets the kernel pick the device number
// (nbdnl.IndexAny) and identifies the owner through the backend identifier.
//
// It has no user-space bookkeeping: the only state is the Pod identity used to
// build "<podUID>/<instanceID>/<connID>". Multiple orchestrators on one node
// therefore never race for a device number.
type IndexAnyAllocator struct {
	PodID      string
	InstanceID string
}

var _ BackendOwner = (*IndexAnyAllocator)(nil)

// NewIndexAnyAllocator returns the agentpod-shape allocator for one orchestrator
// instance. PodID must be the Kubernetes Pod UID (UUID).
func NewIndexAnyAllocator(podID, instanceID string) *IndexAnyAllocator {
	return &IndexAnyAllocator{PodID: podID, InstanceID: instanceID}
}

// GetDevice asks the kernel to choose a free device.
func (a *IndexAnyAllocator) GetDevice(context.Context) (DeviceSlot, error) {
	return nbdnl.IndexAny, nil
}

// BackendIdentifier builds the identifier written into the kernel for one
// connection: "<podUID>/<instanceID>/<connID>".
func (a *IndexAnyAllocator) BackendIdentifier(connectionID string) string {
	return a.PodID + "/" + a.InstanceID + "/" + connectionID
}

// ReleaseDevice waits until the kernel has fully released the device. By
// default it never forces a disconnect: the caller (DirectPathMount.Close) is
// responsible for checking that the backend identifier still belongs to this
// connection before asking for one. With WithForceDisconnect it periodically
// forces the disconnect of a device that does not become free, but only while
// the device's backend identifier still matches WithExpectedBackend. A
// mismatch ends the wait so the device can be left to the fluxlet; an
// unreadable identifier skips that force attempt and keeps polling.
func (a *IndexAnyAllocator) ReleaseDevice(ctx context.Context, idx DeviceSlot, opts ...ReleaseOption) error {
	if idx == nbdnl.IndexAny {
		return nil
	}

	opt := releaseOptions{}
	for _, o := range opts {
		o(&opt)
	}

	if opt.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opt.timeout)
		defer cancel()
	}

	if !opt.infiniteRetry {
		free, err := indexAnyDeviceFree(idx)
		if err != nil {
			return err
		}
		if free {
			return nil
		}

		return DeviceInUseError{}
	}

	attempt := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		free, err := indexAnyDeviceFree(idx)
		if err != nil {
			logger.L().Warn(ctx, "nbd release: failed to check whether device is free, retrying",
				zap.Uint32("device_index", idx),
				zap.Error(err),
			)
		} else if free {
			return nil
		} else {
			attempt++
			if opt.forceDisconnect && attempt%forceDisconnectEveryAttempts == 1 {
				force, stop := a.forceDisconnectAllowed(ctx, idx, opt.expectedBackend)
				if stop {
					return nil
				}
				if force {
					if err := ctx.Err(); err != nil {
						return err
					}
					_ = ForceDisconnect(ctx, idx)
				}
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(indexAnyReleasePollInterval):
		}
	}
}

// forceDisconnectAllowed reports whether a force-disconnect attempt may run.
// stop is true when the device no longer belongs to this mount, in which case
// the caller should end the release instead of waiting for the new owner. An
// unreadable identifier leaves ownership unknown, so force is refused but
// polling continues.
func (a *IndexAnyAllocator) forceDisconnectAllowed(ctx context.Context, idx DeviceSlot, expected string) (force, stop bool) {
	if expected == "" {
		logger.L().Warn(ctx, "nbd release: expected backend identifier is missing, skipping force disconnect",
			zap.Uint32("device_index", idx),
		)

		return false, false
	}

	got, err := readBackendIdentifier(idx)
	if err != nil {
		logger.L().Warn(ctx, "nbd release: backend identifier is unreadable, skipping force disconnect",
			zap.Uint32("device_index", idx),
			zap.String("backend_expected", expected),
			zap.Error(err),
		)

		return false, false
	}

	if got != expected {
		logger.L().Warn(ctx, "nbd release: backend identifier no longer matches, leaving device to the fluxlet",
			zap.Uint32("device_index", idx),
			zap.String("backend_expected", expected),
			zap.String("backend_got", got),
		)

		return false, true
	}

	return true, false
}
