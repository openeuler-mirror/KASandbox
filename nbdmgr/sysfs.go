package nbdmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Device is a single NBD device as seen through sysfs.
//
// PodID/InstanceID/ConnectionID are parsed from /sys/block/nbdX/backend. The
// backend identifier must have exactly three non-empty "/"-separated segments
// "<podUID>/<instanceID>/<connID>"; PodID is the lowercase canonical UUID
// first segment and is empty when that segment is not a valid UUID, so
// non-orchestrator users of NBD never become cleanup targets.
type Device struct {
	// Index is the NBD device number ("nbd<Index>").
	Index uint32
	// Backend is the trimmed /sys/block/nbdX/backend value.
	Backend string
	// PodID is the lowercase canonical UUID first segment of Backend, or empty
	// when Backend is malformed or its first segment is not a UUID.
	PodID string
	// InstanceID and ConnectionID are the remaining two segments of Backend,
	// preserved as-is.
	InstanceID   string
	ConnectionID string
	// PID is the kernel NBD connection owner PID from /sys/block/nbdX/pid; 0
	// when the pid attribute is absent or reports 0.
	PID int
	// SizeBytes is the export size from /sys/block/nbdX/size, whose value is in
	// 512-byte sectors; 0 when unavailable.
	SizeBytes uint64
}

// listDevices scans the sysfs directory once and returns every NBD device that
// currently has a backend identifier, sorted by device index.
//
// Entries without a backend file (free devices, or kernels without backend
// identifier support) are skipped. Other read or parse errors fail the scan so
// an unreadable device does not silently disappear from PodIDs/Cleanup. A
// device whose backend file exists but whose pid file is missing or reports 0
// is still returned: Cleanup reports it as already disconnected and PodIDs
// filters it out.
func (m *Manager) listDevices(ctx context.Context) ([]Device, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	entries, err := m.readDir(m.sysBlockDir)
	if err != nil {
		return nil, fmt.Errorf("nbdmgr: read sysfs %s: %w", m.sysBlockDir, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	devices := make([]Device, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		index, ok := parseDeviceName(entry.Name())
		if !ok {
			continue
		}

		dir := filepath.Join(m.sysBlockDir, entry.Name())

		backend, err := readTrimmed(filepath.Join(dir, "backend"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// No backend file: free device or kernel without backend
				// identifier support.
				continue
			}

			return nil, fmt.Errorf("nbdmgr: read %s: %w", filepath.Join(dir, "backend"), err)
		}

		podID, instanceID, connectionID := parseBackend(backend)

		pid := 0
		rawPID, err := readTrimmed(filepath.Join(dir, "pid"))
		switch {
		case err == nil:
			parsed, parseErr := strconv.Atoi(rawPID)
			if parseErr != nil {
				return nil, fmt.Errorf("nbdmgr: parse %s: %w", filepath.Join(dir, "pid"), parseErr)
			}
			if parsed < 0 {
				return nil, fmt.Errorf("nbdmgr: parse %s: negative pid %q", filepath.Join(dir, "pid"), rawPID)
			}
			pid = parsed
		case errors.Is(err, os.ErrNotExist):
			// The pid attribute only exists while connected; absence means
			// the device is not connected.
		default:
			return nil, fmt.Errorf("nbdmgr: read %s: %w", filepath.Join(dir, "pid"), err)
		}

		var sizeBytes uint64
		rawSize, err := readTrimmed(filepath.Join(dir, "size"))
		switch {
		case err == nil:
			sectors, parseErr := strconv.ParseUint(rawSize, 10, 64)
			if parseErr != nil {
				return nil, fmt.Errorf("nbdmgr: parse %s: %w", filepath.Join(dir, "size"), parseErr)
			}
			sizeBytes = sectors * 512
		case errors.Is(err, os.ErrNotExist):
			// Size is informational; a missing attribute leaves SizeBytes 0.
		default:
			return nil, fmt.Errorf("nbdmgr: read %s: %w", filepath.Join(dir, "size"), err)
		}

		devices = append(devices, Device{
			Index:        index,
			Backend:      backend,
			PodID:        podID,
			InstanceID:   instanceID,
			ConnectionID: connectionID,
			PID:          pid,
			SizeBytes:    sizeBytes,
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sort.Slice(devices, func(i, j int) bool { return devices[i].Index < devices[j].Index })

	return devices, nil
}

// parseDeviceName matches whole NBD devices ("nbd0", "nbd4095") and rejects
// partitions ("nbd0p1") and unrelated entries.
func parseDeviceName(name string) (uint32, bool) {
	rest, ok := strings.CutPrefix(name, "nbd")
	if !ok || rest == "" {
		return 0, false
	}

	value, err := strconv.ParseUint(rest, 10, 32)
	if err != nil {
		return 0, false
	}

	return uint32(value), true
}

// parseBackend splits "<podUID>/<instanceID>/<connID>". It returns an empty
// PodID when the identifier does not have exactly three non-empty segments or
// when the first segment is not a UUID. The returned PodID is the lowercase
// canonical form; InstanceID and ConnectionID are preserved as-is.
func parseBackend(backend string) (podID, instanceID, connectionID string) {
	parts := strings.Split(backend, "/")
	if len(parts) != 3 {
		return "", "", ""
	}

	for _, part := range parts {
		if part == "" {
			return "", "", ""
		}
	}

	podID, ok := canonicalPodID(parts[0])
	if !ok {
		return "", parts[1], parts[2]
	}

	return podID, parts[1], parts[2]
}

// isUUID reports whether s is a canonical 8-4-4-4-12 UUID. Hex digits may be
// upper- or lowercase; canonicalPodID returns the normalized lowercase form.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}

	for i := 0; i < len(s); i++ {
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return false
			}
		default:
			c := s[i]
			isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
			if !isHex {
				return false
			}
		}
	}

	return true
}

// canonicalPodID validates a canonical UUID and returns its lowercase form.
// Kubernetes Pod UIDs are lowercase and the orchestrator writes
// uuid.Parse(...).String(), so normalizing here keeps exact matching reliable.
func canonicalPodID(id string) (string, bool) {
	if !isUUID(id) {
		return "", false
	}

	return strings.ToLower(id), true
}

// readTrimmed reads a sysfs attribute and strips the surrounding whitespace,
// such as the trailing newline the kernel appends to string attributes.
func readTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}

func (m *Manager) readBackend(index uint32) (string, error) {
	return readTrimmed(filepath.Join(m.sysBlockDir, fmt.Sprintf("nbd%d", index), "backend"))
}

func (m *Manager) readPID(index uint32) (int, error) {
	raw, err := readTrimmed(filepath.Join(m.sysBlockDir, fmt.Sprintf("nbd%d", index), "pid"))
	if err != nil {
		return 0, err
	}

	pid, err := strconv.Atoi(raw)
	if err != nil {
		return 0, err
	}
	if pid < 0 {
		return 0, fmt.Errorf("nbdmgr: negative pid %q", raw)
	}

	return pid, nil
}

// isFree reports whether the device is fully detached: pid is 0 and the
// backend file no longer exists.
func (m *Manager) isFree(index uint32) (bool, error) {
	pid, err := m.readPID(index)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	if err != nil {
		pid = 0
	}

	if pid != 0 {
		return false, nil
	}

	_, err = m.readBackend(index)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}

	if err != nil {
		return false, err
	}

	return false, nil
}
