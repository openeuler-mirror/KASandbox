// Package nbdmgr queries and cleans up node-global NBD devices by owner.
//
// Ownership is read from /sys/block/nbdX/backend, which the orchestrator sets
// with NBD_ATTR_BACKEND_IDENTIFIER to "<podUID>/<instanceID>/<connID>". The
// package is Linux-only and reads /sys/block/nbdX/{backend,pid,size}; it
// disconnects devices through nbd generic netlink. It is only used by the
// external fluxlet (agentpod deployment shape): it never watches Pods, never
// talks to the Kubernetes API and never imports the orchestrator's internal
// packages.
package nbdmgr

import (
	"context"
	"os"
	"sort"
	"time"

	"github.com/Merovius/nbd/nbdnl"
)

const (
	defaultSysBlockDir  = "/sys/block"
	defaultFreeTimeout  = 3 * time.Second
	defaultPollInterval = 50 * time.Millisecond
)

// Manager reads NBD state and disconnects devices by Pod owner.
//
// A Manager is immutable after construction and can be used concurrently; the
// kernel serializes the underlying netlink operations. Options are applied
// once by New.
type Manager struct {
	sysBlockDir  string
	freeTimeout  time.Duration
	pollInterval time.Duration
	disconnect   func(ctx context.Context, device uint32) error

	// readDir and scanFn are seams for unit tests (fake sysfs / scan counting).
	readDir func(string) ([]os.DirEntry, error)
	scanFn  func(context.Context) ([]Device, error)
}

// Option configures a Manager.
type Option func(*Manager)

// WithSysBlockDir overrides the sysfs directory (default "/sys/block"). Use it
// when the host sysfs is mounted at a different path inside the fluxlet
// container. An empty dir is ignored.
func WithSysBlockDir(dir string) Option {
	return func(m *Manager) {
		if dir != "" {
			m.sysBlockDir = dir
		}
	}
}

// WithFreeTimeout sets how long Cleanup waits for a disconnected device to
// become fully free (pid 0 and backend gone). Default 3s. Non-positive values
// are ignored.
func WithFreeTimeout(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.freeTimeout = d
		}
	}
}

// WithPollInterval sets how often Cleanup re-checks a device while waiting for
// it to become free. Default 50ms. Non-positive values are ignored.
func WithPollInterval(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.pollInterval = d
		}
	}
}

// WithDisconnect replaces the disconnect implementation. It exists for unit
// tests and for environments that cannot use nbd netlink; a nil fn is ignored.
// The callback receives Cleanup's context, but the default implementation calls
// nbdnl.Disconnect, which cannot itself be cancelled by that context.
func WithDisconnect(fn func(ctx context.Context, device uint32) error) Option {
	return func(m *Manager) {
		if fn != nil {
			m.disconnect = fn
		}
	}
}

// New returns a Manager configured with opts, applied in order. The returned
// Manager has no background goroutines.
func New(opts ...Option) *Manager {
	m := &Manager{
		sysBlockDir:  defaultSysBlockDir,
		freeTimeout:  defaultFreeTimeout,
		pollInterval: defaultPollInterval,
		disconnect: func(_ context.Context, device uint32) error {
			return nbdnl.Disconnect(device)
		},
		readDir: os.ReadDir,
	}

	for _, opt := range opts {
		opt(m)
	}

	return m
}

// PodIDs returns every Pod UID that currently owns at least one connected NBD
// device. The result is deduplicated, sorted ascending and uses lowercase
// canonical UUIDs; devices whose backend identifier is malformed or whose first
// segment is not a UUID are ignored, as are devices whose pid is 0 or missing.
// A cancelled context returns context.Canceled/DeadlineExceeded before scanning
// sysfs.
func (m *Manager) PodIDs(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	devices, err := m.scan(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	set := make(map[string]struct{}, len(devices))
	for _, device := range devices {
		if device.PodID == "" || device.PID == 0 {
			continue
		}
		set[device.PodID] = struct{}{}
	}

	owners := make([]string, 0, len(set))
	for owner := range set {
		owners = append(owners, owner)
	}
	sort.Strings(owners)

	return owners, nil
}

// scan returns the current device list, honouring the unit-test seam.
func (m *Manager) scan(ctx context.Context) ([]Device, error) {
	if m.scanFn != nil {
		return m.scanFn(ctx)
	}

	return m.listDevices(ctx)
}
