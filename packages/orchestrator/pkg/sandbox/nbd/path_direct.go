//go:build linux

package nbd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Merovius/nbd/nbdnl"
	"github.com/mdlayher/genetlink"
	"github.com/mdlayher/netlink"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/hostkernel"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/telemetry"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"

	"github.com/e2b-dev/infra/packages/shared/pkg/env"
)

const (
	// ioTimeout is the per-request timeout for the kernel NBD driver.
	// Must be greater than the backend fetch timeout (60s in streaming_chunk.go)
	// so the dispatch handler has time to respond before the kernel declares
	// the connection dead and returns EIO to the guest.
	ioTimeout = 90 * time.Second

	// deadconnTimeout is how long the kernel waits after an I/O timeout
	// before declaring the NBD connection dead.
	deadconnTimeout = 30 * time.Second

	// disconnectTimeout should not be necessary if the disconnect is reliable
	disconnectTimeout = 30 * time.Second

	// deviceCloseWarnThreshold flags a stalled descriptor release: through a
	// live data path the flush and close finish well under a second.
	deviceCloseWarnThreshold = 5 * time.Second

	// nbdStatusPollInterval paces the NBD_CMD_STATUS polling loops after connect
	// and disconnect. Each status query is a generic-netlink round trip that is
	// serialized with every other NBD netlink command, including other devices
	// NBD_CMD_CONNECT (nbdnl shares one netlink socket per process, and the nbd
	// genetlink family has no parallel_ops), so a tight sleep turns a waiting
	// caller into a syscall spin that competes with them.
	nbdStatusPollInterval = 1 * time.Millisecond
)

var tracer = otel.Tracer("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/nbd")

// connectionsPerDevice returns how many sockets to attach to each NBD device.
// Attaching a socket freezes the device block queue, and the nbd netlink
// commands of all devices are serialized under one kernel-wide lock. On
// Linux 4.19 each freeze waits for an RCU grace period, which is slow enough
// that concurrent sandbox starts queue behind the extra connections, so 4.19
// hosts use a single connection. Other kernels keep the feature-flag value.
func connectionsPerDevice(flagValue int, linux419 bool) int {
	if linux419 && flagValue > 1 {
		return 1
	}

	return flagValue
}

var (
	nbdFlushCounter = utils.Must(meter.Int64Counter("orchestrator.nbd.device.flush",
		metric.WithDescription("Flushes of the kernel NBD device buffers, by outcome. A sync failure means the backend is missing writes the guest was told had landed, so a snapshot exported from it is incomplete."),
		metric.WithUnit("{flush}"),
	))
	// nbdUnwoundCounter is the only signal that a connect which cannot be handed
	// back was torn down rather than stranded. Without it neither the rate of the
	// failure nor the effect of handling it is visible: the pool counters answer
	// the class-level question (acquired - released has a floor that should return
	// to zero), not which path lost a device.
	nbdUnwoundCounter = utils.Must(meter.Int64Counter("orchestrator.nbd.device.unwound",
		metric.WithDescription("Connected NBD devices torn down by Open because it cannot return them, by the stage that failed. Each count is a kernel device and a pool slot that would otherwise be held for the life of the process."),
		metric.WithUnit("{device}"),
	))

	nbdSlowCloseCounter = utils.Must(meter.Int64Counter("orchestrator.nbd.device.close.slow",
		metric.WithDescription("NBD device descriptor releases slower than the watchdog threshold, tagged with the teardown step in progress when the watchdog fired. Close flushes writeback through the descriptor before releasing it, so a slow release is a teardown blocked behind commands the backend is not answering."),
		metric.WithUnit("{close}"),
	))

	nbdCloseDuration = utils.Must(meter.Int64Histogram("orchestrator.nbd.device.close.duration",
		metric.WithDescription("Time to flush writeback and close the NBD device descriptor during mount teardown. The stall watchdog warns past its threshold; this carries the full distribution."),
		metric.WithUnit("ms"),
	))

	nbdFlushSuccess           = metric.WithAttributeSet(attribute.NewSet(attribute.String("result", "success")))
	nbdFlushOpenFailure       = metric.WithAttributeSet(attribute.NewSet(attribute.String("result", "failure"), attribute.String("stage", "open")))
	nbdFlushSyncFailure       = metric.WithAttributeSet(attribute.NewSet(attribute.String("result", "failure"), attribute.String("stage", "sync")))
	nbdFlushInvalidateFailure = metric.WithAttributeSet(attribute.NewSet(attribute.String("result", "failure"), attribute.String("stage", "invalidate")))
)

type DirectPathMount struct {
	cancelfn     context.CancelFunc
	allocator    Allocator
	featureFlags *featureflags.Client

	// backendID is the exact backend identifier of the current connection
	// (agentpod shape only). Empty for the original shapes.
	backendID string

	Backend         block.Device
	deviceIndex     uint32
	blockSize       uint64
	ioTimeout       time.Duration
	deadconnTimeout time.Duration

	// deviceFile is held open for the whole life of the mount so Flush can see
	// every writeback error, not just the ones its own sync produces. The kernel
	// samples the block device's writeback-error sequence when a descriptor is
	// opened and reports only errors recorded after that sample, so a descriptor
	// opened at flush time is blind to a backend failure that happened while the
	// guest was running - which is the failure worth reporting.
	deviceFile *os.File

	// afterConnect runs as soon as nbdnl.Connect has succeeded, before the
	// wait-for-connected poll. Only tests set it, to cancel the context inside
	// the window where the kernel holds the device but Open has not returned it.
	afterConnect func(deviceIndex uint32)

	dispatchers []*Dispatch
	socksClient []*os.File
	socksServer []io.Closer
	// keptServer holds the server ends Quiesce left open; Teardown closes them after the disconnect.
	keptServer *keptEnds
	// disconnectSent is set by SendDisconnect; Teardown then only waits for the device to be released.
	disconnectSent bool
	// watch is nil unless failFastDeadConn is set and Open has succeeded.
	watch *connWatch

	handlersWg sync.WaitGroup
}

// MountOption configures a DirectPathMount.
type MountOption func(*DirectPathMount)

// WithIOTimeout overrides the kernel NBD I/O timeout (default 90s).
func WithIOTimeout(d time.Duration) MountOption {
	return func(m *DirectPathMount) { m.ioTimeout = d }
}

// WithDeadconnTimeout overrides the kernel NBD dead-connection timeout (default 30s).
func WithDeadconnTimeout(d time.Duration) MountOption {
	return func(m *DirectPathMount) { m.deadconnTimeout = d }
}

func NewDirectPathMount(b block.Device, allocator Allocator, featureFlags *featureflags.Client, opts ...MountOption) *DirectPathMount {
	m := &DirectPathMount{
		Backend:         b,
		blockSize:       4096,
		allocator:       allocator,
		featureFlags:    featureFlags,
		socksClient:     make([]*os.File, 0),
		socksServer:     make([]io.Closer, 0),
		deviceIndex:     math.MaxUint32,
		ioTimeout:       ioTimeout,
		deadconnTimeout: deadconnTimeout,
	}

	for _, o := range opts {
		o(m)
	}

	return m
}

// releaseDevice releases a slot through the allocator. The agentpod allocator has
// no slot bookkeeping and returns immediately for IndexAny.
func (d *DirectPathMount) releaseDevice(ctx context.Context, idx DeviceSlot, opts ...ReleaseOption) error {
	return d.allocator.ReleaseDevice(ctx, idx, opts...)
}

// backendStillOwned reports whether disconnecting nbdX is safe. The systemd
// shape owns its pool range and returns true; the agentpod shape must re-read
// /sys/block/nbdX/backend and only touch a device whose exact identifier
// (including connID) still belongs to this mount.
func (d *DirectPathMount) backendStillOwned(ctx context.Context, idx uint32) bool {
	if d.backendID == "" {
		return true
	}

	got, err := readBackendIdentifier(idx)
	if err != nil {
		logger.L().Warn(ctx, "not disconnecting NBD: backend identifier is unreadable",
			zap.Uint32("device_index", idx),
			zap.String("backend_expected", d.backendID),
			zap.Error(err),
		)

		return false
	}

	if got != d.backendID {
		logger.L().Warn(ctx, "not disconnecting NBD: backend identifier no longer matches",
			zap.Uint32("device_index", idx),
			zap.String("backend_expected", d.backendID),
			zap.String("backend_got", got),
		)

		return false
	}

	return true
}

func (d *DirectPathMount) Open(ctx context.Context) (retDeviceIndex uint32, err error) {
	// The connect + wait-for-connected poll loop (and device-pool contention) are
	// otherwise invisible; both add up when this is opened once per measure/resize.
	ctx, span := tracer.Start(ctx, "direct-path-mount-open")

	ctx, d.cancelfn = context.WithCancel(ctx)

	defer func() {
		// Set the device index to the one returned, correctly capture error values
		d.deviceIndex = retDeviceIndex
		span.SetAttributes(attribute.Int64("nbd.device_index", int64(retDeviceIndex)))
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
		logger.L().Debug(ctx, "opening direct path mount", zap.Uint32("device_index", d.deviceIndex), zap.Error(err))
	}()

	telemetry.ReportEvent(ctx, "opening direct path mount")

	size, err := d.Backend.Size(ctx)
	if err != nil {
		return math.MaxUint32, err
	}

	telemetry.ReportEvent(ctx, "got backend size")

	// The agentpod shape attributes every connection with a backend identifier and
	// lets the kernel pick the device; the systemd shape keeps the pool.
	owner, identified := d.allocator.(BackendOwner)

	var deviceIndex uint32

	var watch *connWatch
	for attempt := 1; ; attempt++ {
		deviceIndex, err = d.allocator.GetDevice(ctx)
		if err != nil {
			return math.MaxUint32, err
		}

		telemetry.ReportEvent(ctx, "got device index")

		if identified {
			d.backendID = owner.BackendIdentifier(newConnectionID())
		}

		d.socksClient = make([]*os.File, 0)
		d.socksServer = make([]io.Closer, 0)
		d.dispatchers = make([]*Dispatch, 0)

		connections := connectionsPerDevice(
			d.featureFlags.IntFlag(ctx, featureflags.NBDConnectionsPerDevice),
			hostkernel.IsLinux419(),
		)
		asyncWriteZeroes := d.featureFlags.BoolFlag(ctx, featureflags.NBDAsyncWriteZeroesFlag)

		// One watch per attempt: the handlers of a failed attempt never arm it.
		watch = &connWatch{}
		attemptWatch := watch
		for i := range connections {
			// Close-on-exec: a Firecracker started later would otherwise hold the client end of every device in use.
			sockPair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
			if err != nil {
				closeErr := closeSocketPairs(d.socksClient, d.socksServer)
				releaseErr := d.releaseDevice(ctx, deviceIndex)

				return math.MaxUint32, errors.Join(err, closeErr, releaseErr)
			}

			client := os.NewFile(uintptr(sockPair[0]), "client")
			server := os.NewFile(uintptr(sockPair[1]), "server")
			serverc, err := net.FileConn(server)
			if err != nil {
				// Close the current iteration's FDs (not yet added to d.socksClient/d.socksServer)
				client.Close()
				server.Close()
				closeErr := closeSocketPairs(d.socksClient, d.socksServer)
				releaseErr := d.releaseDevice(ctx, deviceIndex)

				return math.MaxUint32, errors.Join(err, closeErr, releaseErr)
			}
			server.Close()

			dispatch := NewDispatch(serverc, d.Backend, asyncWriteZeroes)
			// Capture deviceIndex for the goroutine closure — it's reassigned on
			// each retry iteration of the outer for-loop (not a range loop, so
			// Go 1.22+ loop variable fix doesn't apply).
			devIdx := deviceIndex
			// Start reading commands on the socket and dispatching them to our provider
			attemptWatch.add()
			d.handlersWg.Go(func() {
				handleErr := dispatch.Handle(ctx)
				// The error is expected to happen if the nbd (socket connection) is closed
				logger.L().Info(ctx, "closing handler for NBD commands",
					zap.Error(handleErr),
					zap.Uint32("device_index", devIdx),
					zap.Int("socket_index", i),
				)
				attemptWatch.done(handleErr == nil || ctx.Err() != nil)
			})

			d.socksServer = append(d.socksServer, serverc)
			d.socksClient = append(d.socksClient, client)
			d.dispatchers = append(d.dispatchers, dispatch)
		}

		var opts []nbdnl.ConnectOption
		opts = append(opts, nbdnl.WithBlockSize(d.blockSize))
		opts = append(opts, nbdnl.WithTimeout(d.ioTimeout))
		opts = append(opts, nbdnl.WithDeadconnTimeout(d.deadconnTimeout))
		if identified {
			opts = append(opts, withBackendIdentifier(d.backendID))
		}

		const flagSendWriteZeroes nbdnl.ServerFlags = 1 << 6 // NBD_FLAG_SEND_WRITE_ZEROES, not in nbdnl
		serverFlags := nbdnl.FlagHasFlags | nbdnl.FlagCanMulticonn |
			nbdnl.FlagSendTrim | flagSendWriteZeroes

		idx, connectErr := nbdnl.Connect(deviceIndex, d.socksClient, uint64(size), 0, serverFlags, opts...)
		if connectErr == nil {
			// The idx should be the same as deviceIndex, because we are connecting to it,
			// but we will use the one returned by nbdnl
			deviceIndex = idx

			if identified {
				got, verifyErr := readBackendIdentifier(deviceIndex)
				if verifyErr != nil || got != d.backendID {
					logger.L().Error(ctx, "backend identifier verification failed, retrying",
						zap.Uint32("device_index", deviceIndex),
						zap.String("backend_expected", d.backendID),
						zap.String("backend_got", got),
						zap.Error(verifyErr),
					)

					closeErr := closeSocketPairs(d.socksClient, d.socksServer)
					if closeErr != nil {
						logger.L().Error(ctx, "error closing socket pairs after verify failure", zap.Error(closeErr))
					}

					// A missing backend file means the kernel connected the
					// device but did not record our identifier (kernels older
					// than 5.14 ignore the attribute). That connection was
					// created by the Connect above, so nobody else can own it:
					// disconnect it before retrying, otherwise every attempt
					// leaks one connected device until the Pod is deleted.
					if errors.Is(verifyErr, os.ErrNotExist) {
						if disconnectErr := ForceDisconnect(ctx, deviceIndex); disconnectErr != nil {
							logger.L().Warn(ctx, "failed to disconnect NBD device without a backend identifier",
								zap.Uint32("device_index", deviceIndex),
								zap.Error(disconnectErr),
							)
						}
					} else if verifyErr == nil {
						// The device carries another connection's identifier;
						// never disconnect it.
						logger.L().Warn(ctx, "backend identifier belongs to another connection, leaving the device connected",
							zap.Uint32("device_index", deviceIndex),
							zap.String("backend_expected", d.backendID),
							zap.String("backend_got", got),
						)
					}

					if attempt >= indexAnyConnectAttempts {
						return math.MaxUint32, fmt.Errorf("%w: backend identifier not confirmed after %d attempts: %w",
							ErrNoFreeNBD, attempt, errors.Join(verifyErr, closeErr))
					}

					select {
					case <-ctx.Done():
						return math.MaxUint32, ctx.Err()
					case <-time.After(indexAnyBackoff(attempt)):
					}

					continue
				}
			}

			if d.afterConnect != nil {
				d.afterConnect(deviceIndex)
			}

			break
		}

		logger.L().Error(ctx, "error opening NBD, retrying", zap.Error(connectErr), zap.Uint32("device_index", deviceIndex))

		// Sometimes (rare), there seems to be a BADF error here. Lets just retry for now...
		// Close things down and try again...
		err := closeSocketPairs(d.socksClient, d.socksServer)
		if err != nil {
			logger.L().Error(ctx, "error closing socket pairs on error opening NBD", zap.Error(err))
		}

		// Release the device back to the pool
		err = d.releaseDevice(ctx, deviceIndex)
		if err != nil {
			logger.L().Error(ctx, "error opening NBD, error releasing device", zap.Error(err), zap.Uint32("device_index", deviceIndex))
		}

		if strings.Contains(connectErr.Error(), "invalid argument") {
			return math.MaxUint32, connectErr
		}

		if identified && attempt >= indexAnyConnectAttempts {
			return math.MaxUint32, fmt.Errorf("%w after %d attempts: %w", ErrNoFreeNBD, attempt, connectErr)
		}

		select {
		case <-ctx.Done():
			return math.MaxUint32, errors.Join(connectErr, ctx.Err())
		case <-time.After(func() time.Duration {
			if identified {
				return indexAnyBackoff(attempt)
			}

			return 25 * time.Millisecond
		}()):
		}
	}

	// Wait until it's connected...
	for {
		select {
		case <-ctx.Done():
			closeErr := d.closeConnected(ctx, deviceIndex, "wait_connected")

			return math.MaxUint32, errors.Join(ctx.Err(), closeErr)
		default:
		}

		telemetry.ReportEvent(ctx, "waiting for NBD connection")

		// Read the sysfs pid attribute, not the netlink status, which queues on the lock of the shared netlink connection.
		if connected, err := isDeviceConnectedIn(sysBlockDir, deviceIndex); err == nil && connected {
			break
		}

		time.Sleep(nbdStatusPollInterval)
	}

	telemetry.ReportEvent(ctx, "connected to NBD")

	// Open the device now, while it is still empty, so the descriptor's
	// writeback-error sample predates every write the guest will make. Flush
	// syncs this descriptor; see the deviceFile field for why a fresh one there
	// would not do.
	devicePath := GetDevicePath(deviceIndex)

	deviceFile, err := os.Open(devicePath)
	if err != nil {
		closeErr := d.closeConnected(ctx, deviceIndex, "device_open")

		return math.MaxUint32, errors.Join(
			fmt.Errorf("error opening NBD device %s: %w", devicePath, err),
			closeErr,
		)
	}

	d.deviceFile = deviceFile

	if failFastDeadConn {
		d.watch = watch
		watch.arm(deviceIndex, func(idx uint32) { d.disconnectDead(ctx, idx) })
	}

	return deviceIndex, nil
}

func (d *DirectPathMount) DeviceIndex() uint32 {
	return d.deviceIndex
}

// closeConnected tears down a device that is connected but that Open cannot
// return. It hands the work to Close rather than unwinding by hand: Close
// cancels the handlers and drains the dispatchers before disconnecting, and
// releases the slot with infinite retry. Close reads the index off the mount,
// and Open's deferred assignment has not run yet, so set it first. The context
// Close is given has to be detached, because Close cancels Open's partway
// through its teardown - and Close's opening flush-and-release of the
// descriptor can block on the backend, canceled context or not.
func (d *DirectPathMount) closeConnected(ctx context.Context, deviceIndex uint32, stage string) error {
	nbdUnwoundCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("stage", stage)))

	// Warn, not Debug: this is rare, it means a device and a pool slot came within
	// one branch of being stranded, and the build failure the caller reports does
	// not name either of them.
	logger.L().Warn(ctx, "tearing down a connected NBD device Open cannot return",
		zap.Uint32("device_index", deviceIndex),
		zap.String("stage", stage),
	)

	d.deviceIndex = deviceIndex

	return d.Close(context.WithoutCancel(ctx))
}

// Flush writes all pending data through the NBD connection and then clears the
// kernel's block-device buffers. Call this before reading or exporting the
// backend directly so it cannot observe writes that are still cached by Linux.
//
// The fsync is the part that can report a failure: writeback errors are
// recorded on the block device's mapping and handed to whoever fsyncs it, so a
// write the kernel acknowledged to the guest but could not deliver to the
// backend surfaces here and nowhere else. It syncs the descriptor Open kept -
// one opened here would only see errors from its own writeback, missing the
// backend failure that happened while the guest was running. BLKFLSBUF writes
// the device back as well, but blkdev_flushbuf() discards sync_blockdev()'s
// return value and always reports success, so it is kept for the invalidation
// that has to follow - by the time it runs, its own writeback has nothing left
// to do. The device is connected without NBD_FLAG_SEND_FLUSH (see Open), which
// leaves the queue without a write cache, so the block layer completes the
// empty flush bio itself and the fsync never turns into an NBD_CMD_FLUSH the
// dispatcher would reject.
func (d *DirectPathMount) Flush(ctx context.Context) error {
	ctx, span := tracer.Start(ctx, "direct-path-mount-flush")
	defer span.End()

	file := d.deviceFile
	if file == nil {
		nbdFlushCounter.Add(ctx, 1, nbdFlushOpenFailure)

		return errors.New("no NBD device open to flush")
	}

	syncErr := file.Sync()
	if syncErr != nil {
		// The backend is now missing writes the guest was told had landed, so
		// anything exported from it is incomplete. Mark the span - the counter
		// says how often this happens, the span says to which sandbox. The
		// error itself is logged by the caller that handles it.
		span.SetAttributes(attribute.Int64("nbd.device_index", int64(d.deviceIndex)))
		span.RecordError(syncErr)
		span.SetStatus(codes.Error, "NBD device writeback failed, backend is missing acknowledged writes")
	}

	invalidateErr := invalidateDevice(file)

	// One flush, one count, so the rate reads as a share of flushes. A lost
	// writeback outranks a stale cache when both fail.
	switch {
	case syncErr != nil:
		nbdFlushCounter.Add(ctx, 1, nbdFlushSyncFailure)
	case invalidateErr != nil:
		nbdFlushCounter.Add(ctx, 1, nbdFlushInvalidateFailure)
	default:
		nbdFlushCounter.Add(ctx, 1, nbdFlushSuccess)
	}

	var errs []error
	if syncErr != nil {
		errs = append(errs, fmt.Errorf("sync NBD device: %w", syncErr))
	}

	if invalidateErr != nil {
		errs = append(errs, fmt.Errorf("flush NBD device buffers: %w", invalidateErr))
	}

	return errors.Join(errs...)
}

// SyncDevice writes the device back without dropping its cache, for the rootfs close under E2B_PAUSE_DEFER_VMM_EXIT.
func (d *DirectPathMount) SyncDevice(_ context.Context) error {
	if d.deviceFile == nil {
		return errors.New("no NBD device open to flush")
	}
	if err := d.deviceFile.Sync(); err != nil {
		return fmt.Errorf("sync NBD device: %w", err)
	}

	return nil
}

// invalidateDevice drops the kernel's block-device cache for the device
// behind file. Callers run it even when the preceding sync failed: the device
// index goes back to the pool either way, and leaving pages of a dead sandbox
// in the cache would outlive the error they are about to return.
func invalidateDevice(file *os.File) error {
	return unix.IoctlSetInt(int(file.Fd()), unix.BLKFLSBUF, 0)
}

func (d *DirectPathMount) Close(ctx context.Context) error {
	ctx, span := tracer.Start(ctx, "direct-path-mount-close")
	defer span.End()

	return errors.Join(d.quiesce(ctx), d.Teardown(ctx))
}

// Quiesce closes the device descriptor and stops the server; once it returns, the backend cache content is final.
func (d *DirectPathMount) Quiesce(ctx context.Context) error {
	ctx, span := tracer.Start(ctx, "direct-path-mount-quiesce")
	defer span.End()

	return d.quiesce(ctx)
}

// quiesce is Quiesce recording on the span of ctx, so that a full Close leaves one span with every step.
func (d *DirectPathMount) quiesce(ctx context.Context) error {
	span := trace.SpanFromContext(ctx)
	var errs []error

	idx := d.deviceIndex

	// Flush and release the descriptor while the dispatchers still
	// serve the device: the kernel's last-close page-cache teardown waits on
	// pages locked by any in-flight request - speculative readahead reads
	// included, not only dirty writeback - and once the data path below is
	// torn down those requests hang until the kernel gives the connection up
	// (deadconnTimeout; ioTimeout + deadconnTimeout for commands already in
	// flight). Closing here lets them complete through the live path instead.
	// The explicit sync covers the second leg: acknowledged writes land
	// before the descriptor goes away, without betting on this descriptor
	// being the device's last opener - it is not whenever a udev probe holds
	// the device open across Close.
	//
	// The intended contract: against a live but unanswering backend this
	// flush holds the device, its pool slot, and the handlers for up to the
	// kernel ceiling (ioTimeout + deadconnTimeout), ahead of the cancel below
	// -- deliberately. Tearing down first was faster only by abandoning
	// writes the kernel had already acknowledged to the guest.
	//
	// Each event marks a step that can block on the backend, so a stall in a
	// trace is attributable to one step instead of one interval covering
	// several. The watchdog fires while the stall is happening -- tagging the
	// step in progress -- then accounts the total on return, so a stuck
	// teardown is visible during the incident and not only after it.
	if d.deviceFile != nil {
		closeStart := time.Now()

		var stage atomic.Value
		stage.Store("sync")
		watchdog := time.AfterFunc(deviceCloseWarnThreshold, func() {
			nbdSlowCloseCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("stage", stage.Load().(string))))
			logger.L().Warn(ctx, "NBD device descriptor close stalled",
				zap.Duration("threshold", deviceCloseWarnThreshold),
				zap.Uint32("device_index", idx),
			)
		})

		telemetry.ReportEvent(ctx, "flushing NBD device writeback")
		if syncErr := d.deviceFile.Sync(); syncErr != nil {
			// Mark the span the way Flush does: the backend is missing writes
			// the guest was told had landed. The error also returns below.
			span.SetAttributes(attribute.Int64("nbd.device_index", int64(idx)))
			span.RecordError(syncErr)
			span.SetStatus(codes.Error, "NBD device writeback failed, backend is missing acknowledged writes")

			errs = append(errs, fmt.Errorf("sync NBD device: %w", syncErr))
		}

		if !skipFlushBuf {
			stage.Store("invalidate")
			if invalidateErr := invalidateDevice(d.deviceFile); invalidateErr != nil {
				errs = append(errs, fmt.Errorf("flush NBD device buffers: %w", invalidateErr))
			}
		}

		stage.Store("descriptor_close")
		telemetry.ReportEvent(ctx, "closing NBD device descriptor")
		if err := d.deviceFile.Close(); err != nil {
			errs = append(errs, fmt.Errorf("error closing NBD device: %w", err))
		}

		if !watchdog.Stop() {
			logger.L().Warn(ctx, "NBD device descriptor close finished after stalling",
				zap.Duration("duration", time.Since(closeStart)),
				zap.Uint32("device_index", idx),
			)
		}

		nbdCloseDuration.Record(ctx, time.Since(closeStart).Milliseconds())

		d.deviceFile = nil
	}

	// The handlers are stopped below on purpose: no early disconnect from here on.
	d.watch.disarm()
	// Cancel the context, which will stop waiting on pending readAt/writeAt...
	telemetry.ReportEvent(ctx, "canceling context")
	if d.cancelfn != nil {
		d.cancelfn()
	}

	// Close all server socket pairs... Clearing the slices keeps a second Close
	// from reporting every socket as already closed, which the Open error path
	// would otherwise trigger for every caller that also closes on failure.
	telemetry.ReportEvent(ctx, "closing socket pairs server")
	kept, closeErrs := stopServing(d.socksServer, quietDisconnect)
	errs = append(errs, closeErrs...)
	if kept != nil {
		d.keptServer = kept
	}

	d.socksServer = nil

	// Now wait until the handlers return
	telemetry.ReportEvent(ctx, "await handlers return")
	d.handlersWg.Wait()

	// Now wait for any pending responses to be sent
	telemetry.ReportEvent(ctx, "waiting for pending responses")
	for _, d := range d.dispatchers {
		d.Drain()
	}

	return errors.Join(errs...)
}

// SendDisconnect asks the kernel to disconnect the device after Quiesce without waiting for its release, so requests
// no server answers fail at once instead of after the I/O timeout; the device stays out of the pool until Teardown.
func (d *DirectPathMount) SendDisconnect(ctx context.Context) {
	if d.deviceIndex == math.MaxUint32 || d.disconnectSent {
		return
	}
	if !d.backendStillOwned(ctx, d.deviceIndex) {
		return
	}
	stopGuard := d.keptServer.guard(quietDisconnectGrace)
	err := disconnectNetlink(d.deviceIndex)
	stopGuard()
	if err != nil {
		logger.L().Warn(ctx, "early NBD disconnect failed, disconnecting in teardown",
			zap.Uint32("device_index", d.deviceIndex), zap.Error(err))
		// Otherwise requests sent to a kept server end wait for Teardown's disconnect, after Firecracker exits.
		d.keptServer.close()

		return
	}
	d.disconnectSent = true
}

// Teardown disconnects the device, closes the client sockets and returns the device to the pool; call it after Quiesce.
func (d *DirectPathMount) Teardown(ctx context.Context) error {
	var errs []error
	idx := d.deviceIndex
	// The device goes back to the pool below; nothing may disconnect it after.
	d.watch.disarm()
	if idx != math.MaxUint32 && !d.backendStillOwned(ctx, idx) {
		// Do not touch a device that may already belong to somebody else.
		logger.L().Warn(ctx, "not disconnecting NBD: backend identifier no longer belongs to this mount",
			zap.Uint32("device_index", idx))
		idx = math.MaxUint32
	}

	// Disconnect NBD
	if idx != math.MaxUint32 {
		var err error
		stopGuard := d.keptServer.guard(quietDisconnectGrace)
		if d.disconnectSent {
			err = waitDisconnected(ctx, idx, disconnectTimeout)
		} else {
			err = disconnectNBDWithTimeout(ctx, idx, disconnectTimeout)
		}
		stopGuard()
		if err != nil {
			if ferr := ForceDisconnect(ctx, idx); ferr != nil {
				errs = append(errs, fmt.Errorf("error disconnecting NBD: %w", errors.Join(err, ferr)))
			} else {
				logger.L().Warn(ctx, "NBD disconnect failed, force disconnect succeeded",
					zap.Uint32("device_index", idx),
					zap.Error(err),
				)
			}
		}
	}

	errs = append(errs, d.keptServer.close()...)
	d.keptServer = nil
	// Close all client socket pairs...
	telemetry.ReportEvent(ctx, "closing socket pairs client")
	for _, v := range d.socksClient {
		err := v.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("error closing socket pair client: %w", err))
		}
	}

	d.socksClient = nil

	// Release the device back to the pool, retry if it is in use
	if idx != math.MaxUint32 {
		telemetry.ReportEvent(ctx, "releasing device to the pool")
		err := d.releaseDevice(ctx, idx,
			WithInfiniteRetry(),
			WithTimeout(mountReleaseTimeout),
			WithForceDisconnect(),
			WithExpectedBackend(d.backendID),
		)
		if err != nil {
			errs = append(errs, fmt.Errorf("error releasing overlay device: %w", err))
		}
	}

	return errors.Join(errs...)
}

func disconnectNBDWithTimeout(ctx context.Context, deviceIndex uint32, timeout time.Duration) error {
	// Now ask to disconnect
	telemetry.ReportEvent(ctx, "disconnecting NBD")
	err := disconnectNetlink(deviceIndex)
	if err != nil {
		return err
	}

	return waitDisconnected(ctx, deviceIndex, timeout)
}

func waitDisconnected(ctx context.Context, deviceIndex uint32, timeout time.Duration) error {
	// Wait until it's completely disconnected...
	telemetry.ReportEvent(ctx, "waiting for complete disconnection")
	ctxTimeout, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		select {
		case <-ctxTimeout.Done():
			return ctxTimeout.Err()
		default:
		}

		// See the connect wait in Open for why this does not ask over netlink.
		if connected, err := isDeviceConnectedIn(sysBlockDir, deviceIndex); err == nil && !connected {
			break
		}
		time.Sleep(nbdStatusPollInterval)
	}

	return nil
}

func DisconnectDevice(ctx context.Context, deviceIndex DeviceSlot) error {
	return disconnectNBDWithTimeout(ctx, deviceIndex, disconnectTimeout)
}

func closeSocketPairs(socksClient []*os.File, socksServer []io.Closer) error {
	var errs []error
	for _, sock := range socksClient {
		if sock != nil {
			errs = append(errs, sock.Close())
		}
	}
	for _, sock := range socksServer {
		if sock != nil {
			errs = append(errs, sock.Close())
		}
	}

	return errors.Join(errs...)
}

// quietDisconnect keeps the server ends open until the disconnect is requested, so the kernel logs no error for it.
var quietDisconnect = env.SwitchOn("E2B_NBD_QUIET_DISCONNECT")

// quietDisconnectGrace bounds a disconnect with kept server ends: unread requests may fill the socket, and the kernel
// would then block sending NBD_CMD_DISC under genl_mutex. Closing the ends fails those sends at once.
const quietDisconnectGrace = 2 * time.Second

type readDeadliner interface {
	SetReadDeadline(t time.Time) error
}

// stopServing closes the server ends; with quiet, those taking a read deadline get one in the past and are kept.
func stopServing(conns []io.Closer, quiet bool) (kept *keptEnds, errs []error) {
	var keep []io.Closer
	for _, c := range conns {
		if quiet {
			if rd, ok := c.(readDeadliner); ok && rd.SetReadDeadline(time.Unix(1, 0)) == nil {
				keep = append(keep, c)

				continue
			}
			// Closed now: the kernel logs the disconnect of this socket.
			fallback.Note(nil, "nbd.quiet_disconnect", "deadline") //nolint:staticcheck // no ctx here
		}
		if err := c.Close(); err != nil {
			errs = append(errs, fmt.Errorf("error closing server pair: %w", err))
		}
	}
	if len(keep) == 0 {
		return nil, errs
	}

	return &keptEnds{conns: keep}, errs
}

// keptEnds are the server ends Quiesce left open. A nil *keptEnds holds none.
type keptEnds struct {
	once  sync.Once
	conns []io.Closer
	errs  []error
}

// close closes the ends once; later calls wait for the first and return its errors.
func (k *keptEnds) close() []error {
	if k == nil {
		return nil
	}
	k.once.Do(func() {
		for _, c := range k.conns {
			if err := c.Close(); err != nil {
				k.errs = append(k.errs, fmt.Errorf("error closing server pair: %w", err))
			}
		}
	})

	return k.errs
}

func (k *keptEnds) guard(grace time.Duration) (stop func()) {
	if k == nil {
		return func() {}
	}
	t := time.AfterFunc(grace, func() { k.close() })

	return func() { t.Stop() }
}

// failFastDeadConn disconnects a device as soon as no handler serves its connections, failing its commands at once.
var failFastDeadConn = env.SwitchOn("E2B_NBD_FAIL_FAST")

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

// asyncTeardown leaves the NBD disconnect and the device return of a rootfs close to the background.
var asyncTeardown = env.SwitchOn("E2B_NBD_ASYNC_TEARDOWN")

// skipFlushBuf leaves BLKFLSBUF out of the rootfs close; on with E2B_PAUSE_DEFER_VMM_EXIT. Safe: nbd_config_put drops
// the device cache when the last reference goes, and no new connection attaches to the device before, so nothing reads
// the previous sandbox's pages.
var skipFlushBuf = asyncTeardown && env.SwitchOn("E2B_PAUSE_DEFER_VMM_EXIT")

func SkipFlushBuf() bool {
	return skipFlushBuf
}

func AsyncTeardown() bool {
	return asyncTeardown
}

func disconnectNetlink(idx uint32) error {
	if !asyncTeardown {
		return nbdnl.Disconnect(idx)
	}

	return disconnectOwnConn(idx)
}

// nbd genetlink numbers of include/uapi/linux/nbd-netlink.h, as in nbdnl.
const (
	nbdGenlFamily        = "nbd"
	nbdGenlCmdDisconnect = 2
	nbdGenlAttrIndex     = 1
)

// nbdFamily caches the nbd family ID; 0, which generic netlink never assigns, means not looked up yet.
var nbdFamily atomic.Uint32

func disconnectOwnConn(idx uint32) error {
	c, err := genetlink.Dial(nil)
	if err != nil {
		return err
	}
	defer c.Close()
	// Only a successful lookup is cached, so disconnects before the nbd module is loaded look it up again.
	family := uint16(nbdFamily.Load())
	if family == 0 {
		f, err := c.GetFamily(nbdGenlFamily)
		if err != nil {
			return err
		}
		family = f.ID
		nbdFamily.Store(uint32(family))
	}
	e := netlink.NewAttributeEncoder()
	e.Uint32(nbdGenlAttrIndex, idx)
	body, err := e.Encode()
	if err != nil {
		return err
	}
	// nbd_genl_disconnect sends no reply, so request a netlink acknowledgement.
	_, err = c.Execute(genetlink.Message{
		Header: genetlink.Header{Command: nbdGenlCmdDisconnect},
		Data:   body,
	}, family, netlink.Request|netlink.Acknowledge)

	return err
}
