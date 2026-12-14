package nbdmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"
)

// ErrInvalidPodID is returned, wrapped with the offending value, when Cleanup
// receives a pod ID that is not a canonical UUID. No device is touched in that
// case.
var ErrInvalidPodID = errors.New("nbdmgr: invalid pod ID")

// SkipReason explains why Cleanup intentionally left a device alone.
type SkipReason string

// Skip reasons reported in CleanupReport.Skipped.
const (
	// ReasonBackendChanged means the device's backend identifier changed between
	// the scan and the second read, so it no longer belongs to the scanned
	// connection.
	ReasonBackendChanged SkipReason = "backend changed"
	// ReasonAlreadyDisconnected means the device is already detached: its pid is
	// 0 or its backend attribute disappeared.
	ReasonAlreadyDisconnected SkipReason = "already disconnected"
)

// CleanupReport describes what Cleanup did. On a successful (nil error) return
// every device matched to one of PodIDs appears in exactly one of
// Disconnected, Skipped and Failed. When Cleanup returns a non-nil error (for
// example context cancellation or an unreadable sysfs) the report may be
// partial.
type CleanupReport struct {
	PodIDs       []string  // deduplicated, normalized and sorted input pod IDs
	Matched      int       // devices owned by one of PodIDs; partial on error
	Disconnected []Device  // devices successfully disconnected (or released)
	Skipped      []Skip    // devices Cleanup deliberately left alone
	Failed       []Failure // devices Cleanup could not inspect or disconnect
}

// Err aggregates the per-device failures in Failed. The error returned by
// Cleanup itself only reports whole-operation failures (invalid input,
// unreadable sysfs, cancelled context); callers should check both.
func (r CleanupReport) Err() error {
	if len(r.Failed) == 0 {
		return nil
	}

	errs := make([]error, 0, len(r.Failed))
	for _, failure := range r.Failed {
		errs = append(errs, fmt.Errorf("nbdmgr: nbd%d (%s, pod %s): %w",
			failure.Index, failure.Backend, failure.PodID, failure.Err))
	}

	return errors.Join(errs...)
}

// Skip is a device that Cleanup intentionally did not disconnect.
type Skip struct {
	PodID   string     // normalized Pod UID parsed from Backend
	Index   uint32     // NBD device number (/dev/nbd<Index>)
	Backend string     // backend identifier observed by the scan
	Reason  SkipReason // why the device was skipped
}

// Failure is a device that Cleanup matched but could not inspect or disconnect.
type Failure struct {
	PodID   string // normalized Pod UID parsed from Backend
	Index   uint32 // NBD device number (/dev/nbd<Index>)
	Backend string // backend identifier observed by the scan
	Err     error  // why the device could not be inspected or disconnected
}

// Cleanup disconnects every NBD device owned by one of podIDs.
//
// Semantics:
//   - Pod IDs are validated as canonical UUIDs (case-insensitive), normalized
//     to lowercase, deduplicated and sorted. If any input is invalid, a zero
//     report and an error wrapping ErrInvalidPodID are returned and no device
//     is touched.
//   - nil/empty input is a no-op returning (zero report, nil).
//   - sysfs is scanned once and devices are matched by exact PodID equality.
//   - A device is disconnected only when a second backend read still matches
//     and the pid attribute reports a live connection. A device whose backend
//     changed is skipped; a device whose backend/pid file disappeared or whose
//     pid is 0 is reported as already disconnected.
//   - A device reused by another owner before it becomes fully free is still
//     reported in Disconnected: this connection is already gone and the reused
//     device is never touched again.
//   - Per-device inspection and disconnect failures are collected in the report
//     and do not stop the remaining devices. Callers must check report.Err();
//     the returned error only reports whole-operation failures (invalid input,
//     unreadable sysfs, cancelled context). On a non-nil error the report may be
//     partial.
//   - The call is idempotent: after the kernel removes the backend attribute a
//     repeated Cleanup has Matched == 0. A transient device whose backend file
//     is still present but pid is 0 is reported as ReasonAlreadyDisconnected.
//   - The second backend read narrows, but cannot eliminate, the window between
//     the ownership check and the netlink disconnect; a device reused by another
//     Pod in that window may still be disconnected. The kernel NBD disconnect
//     API takes only a device number, so ownership enforcement is best-effort.
//   - The context is checked before the scan, between devices and while waiting
//     for a device to become free. The default disconnect implementation calls
//     nbdnl.Disconnect, which cannot itself be cancelled by the context.
func (m *Manager) Cleanup(ctx context.Context, podIDs []string) (CleanupReport, error) {
	ids, err := normalizePodIDs(podIDs)
	if err != nil {
		return CleanupReport{}, err
	}

	if len(ids) == 0 {
		return CleanupReport{}, nil
	}

	report := CleanupReport{PodIDs: ids}

	if err := ctx.Err(); err != nil {
		return report, err
	}

	devices, err := m.scan(ctx)
	if err != nil {
		return report, err
	}

	// Process devices in ascending device-number order for deterministic
	// reports, regardless of the order sysfs returned.
	sorted := make([]Device, len(devices))
	copy(sorted, devices)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Index < sorted[j].Index })

	owned := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		owned[id] = struct{}{}
	}

	for _, device := range sorted {
		if err := ctx.Err(); err != nil {
			return report, err
		}

		if device.PodID == "" {
			continue
		}
		if _, ok := owned[device.PodID]; !ok {
			continue
		}

		report.Matched++

		// Second backend read: shrink the window in which the device could
		// have been reused by another Pod since the scan.
		backend, err := m.readBackend(device.Index)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				report.Skipped = append(report.Skipped, Skip{
					PodID:   device.PodID,
					Index:   device.Index,
					Backend: device.Backend,
					Reason:  ReasonAlreadyDisconnected,
				})

				continue
			}

			report.Failed = append(report.Failed, Failure{
				PodID:   device.PodID,
				Index:   device.Index,
				Backend: device.Backend,
				Err:     fmt.Errorf("read backend identifier: %w", err),
			})

			continue
		}
		if backend != device.Backend {
			report.Skipped = append(report.Skipped, Skip{
				PodID:   device.PodID,
				Index:   device.Index,
				Backend: device.Backend,
				Reason:  ReasonBackendChanged,
			})

			continue
		}

		pid, err := m.readPID(device.Index)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				pid = 0
			} else {
				report.Failed = append(report.Failed, Failure{
					PodID:   device.PodID,
					Index:   device.Index,
					Backend: device.Backend,
					Err:     fmt.Errorf("read pid: %w", err),
				})

				continue
			}
		}
		if pid <= 0 {
			report.Skipped = append(report.Skipped, Skip{
				PodID:   device.PodID,
				Index:   device.Index,
				Backend: device.Backend,
				Reason:  ReasonAlreadyDisconnected,
			})

			continue
		}

		if err := m.disconnect(ctx, device.Index); err != nil {
			released, checkErr := m.released(device.Index, device.Backend)
			if checkErr == nil && released {
				// Somebody else (or an earlier attempt) already disconnected
				// it; treat as success to keep the call idempotent.
				report.Disconnected = append(report.Disconnected, device)

				continue
			}
			if checkErr != nil {
				err = errors.Join(err, fmt.Errorf("check released state: %w", checkErr))
			}

			report.Failed = append(report.Failed, Failure{
				PodID:   device.PodID,
				Index:   device.Index,
				Backend: device.Backend,
				Err:     err,
			})

			continue
		}

		if err := m.waitFree(ctx, device.Index, device.Backend); err != nil {
			report.Failed = append(report.Failed, Failure{
				PodID:   device.PodID,
				Index:   device.Index,
				Backend: device.Backend,
				Err:     err,
			})

			if ctxErr := ctx.Err(); ctxErr != nil {
				return report, ctxErr
			}

			continue
		}

		report.Disconnected = append(report.Disconnected, device)
	}

	return report, nil
}

// waitFree waits until the kernel has fully released the device: pid is 0 and
// the backend attribute is gone. A device reused by another connection before
// it becomes free counts as released, because this connection is already gone;
// the reused device is never touched again.
func (m *Manager) waitFree(ctx context.Context, index uint32, expectedBackend string) error {
	deadline := time.Now().Add(m.freeTimeout)
	timer := time.NewTimer(m.pollInterval)
	defer timer.Stop()

	for {
		released, err := m.released(index, expectedBackend)
		if err != nil {
			return err
		}
		if released {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("nbdmgr: device nbd%d still not free after %s", index, m.freeTimeout)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			timer.Reset(m.pollInterval)
		}
	}
}

// released reports whether the connection identified by expectedBackend is no
// longer attached to nbd<index>. It is true when the device is fully free or
// has already been reused with a different backend identifier.
func (m *Manager) released(index uint32, expectedBackend string) (bool, error) {
	free, err := m.isFree(index)
	if err != nil {
		return false, err
	}
	if free {
		return true, nil
	}

	backend, err := m.readBackend(index)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The backend file is being removed while pid is still present;
			// keep waiting for the device to become fully free.
			return false, nil
		}

		return false, fmt.Errorf("read backend identifier: %w", err)
	}

	return backend != expectedBackend, nil
}

func normalizePodIDs(podIDs []string) ([]string, error) {
	set := make(map[string]struct{}, len(podIDs))
	for _, id := range podIDs {
		canonical, ok := canonicalPodID(id)
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrInvalidPodID, id)
		}
		set[canonical] = struct{}{}
	}

	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)

	return out, nil
}
