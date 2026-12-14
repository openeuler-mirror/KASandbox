package nbdmgr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	podA = "11111111-1111-4111-8111-111111111111"
	podB = "22222222-2222-4222-8222-222222222222"
	podC = "33333333-3333-4333-8333-333333333333"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// addDevice creates a fake /sys/block/nbdN entry.
func addDevice(t *testing.T, dir, name, backend string, pid int, sizeSectors uint64) {
	t.Helper()

	deviceDir := filepath.Join(dir, name)
	if err := os.MkdirAll(deviceDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", deviceDir, err)
	}

	if backend != "" {
		writeFile(t, filepath.Join(deviceDir, "backend"), backend+"\n")
	}
	writeFile(t, filepath.Join(deviceDir, "pid"), fmt.Sprintf("%d\n", pid))
	if sizeSectors > 0 {
		writeFile(t, filepath.Join(deviceDir, "size"), fmt.Sprintf("%d\n", sizeSectors))
	}
}

// freeOnDisconnect returns a fake disconnect that removes the backend file and
// zeroes pid, emulating the kernel.
func freeOnDisconnect(t *testing.T, dir string) func(context.Context, uint32) error {
	t.Helper()

	return func(_ context.Context, index uint32) error {
		deviceDir := filepath.Join(dir, fmt.Sprintf("nbd%d", index))
		if err := os.Remove(filepath.Join(deviceDir, "backend")); err != nil {
			return err
		}
		writeFile(t, filepath.Join(deviceDir, "pid"), "0\n")

		return nil
	}
}

func TestParseBackend(t *testing.T) {
	t.Parallel()

	valid := podA + "/instance/conn-1"
	podID, instanceID, connID := parseBackend(valid)
	if podID != podA || instanceID != "instance" || connID != "conn-1" {
		t.Fatalf("parseBackend(%q) = %q,%q,%q", valid, podID, instanceID, connID)
	}

	upper := strings.ToUpper(podA) + "/instance/conn-1"
	podID, instanceID, connID = parseBackend(upper)
	if podID != podA || instanceID != "instance" || connID != "conn-1" {
		t.Fatalf("parseBackend(%q) = %q,%q,%q, want canonical pod ID", upper, podID, instanceID, connID)
	}

	if podID, _, _ := parseBackend("hostname/instance/conn"); podID != "" {
		t.Fatalf("non-UUID first segment must not become PodID, got %q", podID)
	}

	for _, backend := range []string{"", "a", "a/b", "//conn", podA + "//conn", podA + "/instance/", podA + "/instance/conn/extra"} {
		podID, instanceID, connID := parseBackend(backend)
		if podID != "" || instanceID != "" || connID != "" {
			t.Fatalf("parseBackend(%q) = %q,%q,%q, want empty", backend, podID, instanceID, connID)
		}
	}
}

func TestParseDeviceName(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		index uint32
		ok    bool
	}{
		"nbd0":     {0, true},
		"nbd4095":  {4095, true},
		"nbd0p1":   {0, false},
		"nbd":      {0, false},
		"nbd-1":    {0, false},
		"nbd1abc":  {0, false},
		"sda":      {0, false},
		"nbd 12":   {0, false},
		"nbd00001": {1, true},
	}

	for name, want := range cases {
		index, ok := parseDeviceName(name)
		if ok != want.ok || index != want.index {
			t.Fatalf("parseDeviceName(%q) = %d,%v; want %d,%v", name, index, ok, want.index, want.ok)
		}
	}
}

func TestIsUUID(t *testing.T) {
	t.Parallel()

	valid := []string{
		podA,
		"3b2d56db-5f5a-4a9e-9c3e-1b7a2c9d8e4f",
		"3B2D56DB-5F5A-4A9E-9C3E-1B7A2C9D8E4F",
	}
	for _, id := range valid {
		if !isUUID(id) {
			t.Fatalf("isUUID(%q) = false, want true", id)
		}
	}

	invalid := []string{
		"",
		"hostname",
		"3b2d56db-5f5a-4a9e-9c3e-1b7a2c9d8e4",
		"3b2d56db-5f5a-4a9e-9c3e-1b7a2c9d8e4f-extra",
		"3b2d56db5f5a4a9e9c3e1b7a2c9d8e4f",
		"3b2d56db-5f5a-4a9e-9c3e-1b7a2c9d8e4g",
		"3b2d56db_5f5a_4a9e_9c3e_1b7a2c9d8e4f",
	}
	for _, id := range invalid {
		if isUUID(id) {
			t.Fatalf("isUUID(%q) = true, want false", id)
		}
	}
}

func TestPodIDsScan(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance-a/conn-1", 100, 2048)
	addDevice(t, dir, "nbd1", podA+"/instance-a/conn-2", 101, 4096)
	addDevice(t, dir, "nbd2", podB+"/instance-b/conn-3", 102, 1024)
	// Non-UUID owner: parsed as a device, but never reported as a Pod owner.
	addDevice(t, dir, "nbd3", "hostname/instance/conn", 103, 512)
	// Disconnected device: backend file still present, pid 0.
	addDevice(t, dir, "nbd4", podC+"/instance-c/conn-4", 0, 512)
	// Partition: must be ignored entirely.
	addDevice(t, dir, "nbd5p1", podC+"/instance/conn", 105, 512)
	// Device without backend: free device, ignored.
	addDevice(t, dir, "nbd6", "", 0, 0)

	m := New(WithSysBlockDir(dir))

	ids, err := m.PodIDs(context.Background())
	if err != nil {
		t.Fatalf("PodIDs: %v", err)
	}
	if len(ids) != 2 || ids[0] != podA || ids[1] != podB {
		t.Fatalf("PodIDs = %v, want [%s %s]", ids, podA, podB)
	}

	devices, err := m.listDevices(context.Background())
	if err != nil {
		t.Fatalf("listDevices: %v", err)
	}
	if len(devices) != 5 {
		t.Fatalf("listDevices returned %d devices, want 5: %+v", len(devices), devices)
	}
	if devices[0].Index != 0 || devices[0].PodID != podA || devices[0].InstanceID != "instance-a" || devices[0].ConnectionID != "conn-1" {
		t.Fatalf("unexpected first device: %+v", devices[0])
	}
	if devices[0].PID != 100 || devices[0].SizeBytes != 2048*512 {
		t.Fatalf("unexpected first device pid/size: %+v", devices[0])
	}
	if devices[3].PodID != "" {
		t.Fatalf("hostname backend must have empty PodID: %+v", devices[3])
	}
	if devices[3].InstanceID != "instance" || devices[3].ConnectionID != "conn" {
		t.Fatalf("hostname backend segments parsed wrong: %+v", devices[3])
	}
}

func TestPodIDsMissingDir(t *testing.T) {
	t.Parallel()

	m := New(WithSysBlockDir(filepath.Join(t.TempDir(), "missing")))

	if _, err := m.PodIDs(context.Background()); err == nil {
		t.Fatal("PodIDs must fail when sysfs is unreadable")
	}
}

func TestCleanupOnlyMatchingPod(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn-a", 100, 512)
	addDevice(t, dir, "nbd1", podB+"/instance/conn-b", 101, 512)

	var disconnected []uint32
	m := New(
		WithSysBlockDir(dir),
		WithDisconnect(func(ctx context.Context, index uint32) error {
			disconnected = append(disconnected, index)

			return freeOnDisconnect(t, dir)(ctx, index)
		}),
	)

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if report.Matched != 1 || len(report.Disconnected) != 1 || len(report.Skipped) != 0 || len(report.Failed) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.Disconnected[0].PodID != podA || report.Disconnected[0].Index != 0 {
		t.Fatalf("unexpected disconnected entry: %+v", report.Disconnected[0])
	}
	if len(disconnected) != 1 || disconnected[0] != 0 {
		t.Fatalf("disconnect calls = %v, want [0]", disconnected)
	}
	if _, err := os.Stat(filepath.Join(dir, "nbd1", "backend")); err != nil {
		t.Fatalf("pod B device must stay connected: %v", err)
	}
}

func TestCleanupDedupesInput(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 100, 512)

	m := New(WithSysBlockDir(dir), WithDisconnect(freeOnDisconnect(t, dir)))

	report, err := m.Cleanup(context.Background(), []string{podA, podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(report.PodIDs) != 1 || report.PodIDs[0] != podA {
		t.Fatalf("report.PodIDs = %v, want [%s]", report.PodIDs, podA)
	}
	if report.Matched != 1 {
		t.Fatalf("Matched = %d, want 1", report.Matched)
	}
}

func TestCleanupNilAndEmptyInput(t *testing.T) {
	t.Parallel()

	for _, input := range [][]string{nil, {}} {
		scanned := false
		m := New(WithSysBlockDir(t.TempDir()), WithDisconnect(func(context.Context, uint32) error {
			t.Fatal("disconnect must not be called for empty input")

			return nil
		}))
		m.scanFn = func(context.Context) ([]Device, error) {
			scanned = true

			return nil, nil
		}

		report, err := m.Cleanup(context.Background(), input)
		if err != nil {
			t.Fatalf("Cleanup(%v): %v", input, err)
		}
		if report.Matched != 0 || len(report.PodIDs) != 0 {
			t.Fatalf("expected zero report, got %+v", report)
		}
		if scanned {
			t.Fatal("sysfs must not be scanned for empty input")
		}
	}
}

func TestCleanupRejectsInvalidPodIDBeforeAnyAction(t *testing.T) {
	t.Parallel()

	scanned := false
	m := New(WithSysBlockDir(t.TempDir()), WithDisconnect(func(context.Context, uint32) error {
		t.Fatal("disconnect must not be called for invalid input")

		return nil
	}))
	m.scanFn = func(context.Context) ([]Device, error) {
		scanned = true

		return nil, nil
	}

	for _, tc := range []struct {
		input []string
		bad   string
	}{
		{[]string{"not-a-uuid"}, "not-a-uuid"},
		{[]string{podA, "hostname"}, "hostname"},
		{[]string{""}, `""`},
	} {
		report, err := m.Cleanup(context.Background(), tc.input)
		if !errors.Is(err, ErrInvalidPodID) {
			t.Fatalf("Cleanup(%v) error = %v, want ErrInvalidPodID", tc.input, err)
		}
		if !strings.Contains(err.Error(), tc.bad) {
			t.Fatalf("Cleanup(%v) error = %q, want it to name the invalid pod ID %q", tc.input, err, tc.bad)
		}
		if report.Matched != 0 || len(report.Disconnected) != 0 || len(report.Skipped) != 0 || len(report.Failed) != 0 {
			t.Fatalf("Cleanup(%v) returned non-zero report: %+v", tc.input, report)
		}
	}
	if scanned {
		t.Fatal("sysfs must not be scanned for invalid input")
	}
}

func TestCleanupSkipsBackendChanged(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn-new", 100, 512)

	m := New(WithSysBlockDir(dir), WithDisconnect(func(context.Context, uint32) error {
		t.Fatal("disconnect must not be called when backend changed")

		return nil
	}))
	// The scan observed an older backend than the one currently on the device.
	m.scanFn = func(context.Context) ([]Device, error) {
		return []Device{{Index: 0, Backend: podA + "/instance/conn-old", PodID: podA, PID: 100}}, nil
	}

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if report.Matched != 1 || len(report.Skipped) != 1 || len(report.Disconnected) != 0 || len(report.Failed) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.Skipped[0].Reason != ReasonBackendChanged {
		t.Fatalf("skip reason = %q, want %q", report.Skipped[0].Reason, ReasonBackendChanged)
	}
}

func TestCleanupAlreadyDisconnected(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 0, 512)

	m := New(WithSysBlockDir(dir), WithDisconnect(func(context.Context, uint32) error {
		t.Fatal("disconnect must not be called for an already free device")

		return nil
	}))

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(report.Skipped) != 1 || report.Skipped[0].Reason != ReasonAlreadyDisconnected {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestCleanupDisconnectErrorButDeviceFree(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 100, 512)

	m := New(WithSysBlockDir(dir), WithDisconnect(func(ctx context.Context, index uint32) error {
		// Disconnect reports an error but the device is already gone.
		_ = freeOnDisconnect(t, dir)(ctx, index)

		return errors.New("netlink: device is not connected")
	}))

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(report.Disconnected) != 1 || len(report.Failed) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestCleanupDisconnectErrorLeavesFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 100, 512)

	m := New(WithSysBlockDir(dir), WithDisconnect(func(context.Context, uint32) error {
		return errors.New("boom")
	}))

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup must only return whole-operation errors, got %v", err)
	}
	if len(report.Failed) != 1 || report.Failed[0].Index != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.Err() == nil {
		t.Fatal("report.Err() must aggregate the failure")
	}
}

func TestCleanupWaitTimeoutAndContinuesWithOtherDevices(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn-0", 100, 512)
	addDevice(t, dir, "nbd1", podA+"/instance/conn-1", 101, 512)

	var calls []uint32
	m := New(
		WithSysBlockDir(dir),
		WithFreeTimeout(50*time.Millisecond),
		WithPollInterval(5*time.Millisecond),
		WithDisconnect(func(_ context.Context, index uint32) error {
			calls = append(calls, index)
			// nbd0 never becomes free; nbd1 does.
			if index == 1 {
				_ = os.Remove(filepath.Join(dir, "nbd1", "backend"))
				writeFile(t, filepath.Join(dir, "nbd1", "pid"), "0\n")
			}

			return nil
		}),
	)

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("disconnect calls = %v, want both devices", calls)
	}
	if len(report.Disconnected) != 1 || report.Disconnected[0].Index != 1 {
		t.Fatalf("unexpected disconnected: %+v", report.Disconnected)
	}
	if len(report.Failed) != 1 || report.Failed[0].Index != 0 {
		t.Fatalf("unexpected failed: %+v", report.Failed)
	}
}

func TestCleanupIdempotent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 100, 512)

	disconnects := 0
	m := New(WithSysBlockDir(dir), WithDisconnect(func(ctx context.Context, index uint32) error {
		disconnects++

		return freeOnDisconnect(t, dir)(ctx, index)
	}))

	first, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil || len(first.Disconnected) != 1 {
		t.Fatalf("first Cleanup: %+v, %v", first, err)
	}

	second, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("second Cleanup: %v", err)
	}
	if second.Matched != 0 || len(second.Disconnected) != 0 {
		t.Fatalf("second Cleanup should be a no-op, got %+v", second)
	}
	if disconnects != 1 {
		t.Fatalf("disconnect called %d times, want 1", disconnects)
	}
}

func TestCleanupContextCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	m := New(WithSysBlockDir(t.TempDir()), WithDisconnect(func(context.Context, uint32) error {
		t.Fatal("disconnect must not be called with a cancelled context")

		return nil
	}))

	if _, err := m.Cleanup(ctx, []string{podA}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Cleanup error = %v, want context.Canceled", err)
	}
}

func TestCleanupScansSysfsOnceForBatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn-a", 100, 512)
	addDevice(t, dir, "nbd1", podB+"/instance/conn-b", 101, 512)

	m := New(WithSysBlockDir(dir), WithDisconnect(freeOnDisconnect(t, dir)))

	scans := 0
	realScan := m.listDevices
	m.scanFn = func(ctx context.Context) ([]Device, error) {
		scans++

		return realScan(ctx)
	}

	report, err := m.Cleanup(context.Background(), []string{podA, podB})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if scans != 1 {
		t.Fatalf("sysfs scanned %d times, want 1", scans)
	}
	if report.Matched != 2 || len(report.Disconnected) != 2 {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestCleanupReportErr(t *testing.T) {
	t.Parallel()

	if err := (CleanupReport{}).Err(); err != nil {
		t.Fatalf("empty report Err() = %v, want nil", err)
	}

	report := CleanupReport{Failed: []Failure{{Index: 1, Backend: "x", PodID: podA, Err: errors.New("boom")}}}
	if err := report.Err(); err == nil {
		t.Fatal("report.Err() = nil, want error")
	}
}

func TestPodIDsCanonicalizesPodID(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", strings.ToUpper(podA)+"/instance/conn", 100, 512)

	ids, err := New(WithSysBlockDir(dir)).PodIDs(context.Background())
	if err != nil {
		t.Fatalf("PodIDs: %v", err)
	}
	if len(ids) != 1 || ids[0] != podA {
		t.Fatalf("PodIDs = %v, want canonical [%s]", ids, podA)
	}
}

func TestPodIDsContextCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "missing")} {
		if _, err := New(WithSysBlockDir(dir)).PodIDs(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("PodIDs(%q) error = %v, want context.Canceled", dir, err)
		}
	}
}

func TestPodIDsFailsOnMalformedDeviceAttribute(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 100, 512)
	writeFile(t, filepath.Join(dir, "nbd0", "pid"), "not-a-pid\n")

	if _, err := New(WithSysBlockDir(dir)).PodIDs(context.Background()); err == nil {
		t.Fatal("PodIDs must fail instead of silently dropping a malformed device")
	}
}

func TestCleanupCanonicalizesPodIDs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 100, 512)

	m := New(WithSysBlockDir(dir), WithDisconnect(freeOnDisconnect(t, dir)))
	report, err := m.Cleanup(context.Background(), []string{strings.ToUpper(podA), podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(report.PodIDs) != 1 || report.PodIDs[0] != podA {
		t.Fatalf("report.PodIDs = %v, want canonical [%s]", report.PodIDs, podA)
	}
	if report.Matched != 1 || len(report.Disconnected) != 1 || len(report.Skipped) != 0 || len(report.Failed) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestCleanupSkipsDeviceWhoseBackendDisappeared(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	m := New(WithSysBlockDir(dir), WithDisconnect(func(context.Context, uint32) error {
		t.Fatal("disconnect must not be called after the backend disappeared")

		return nil
	}))
	m.scanFn = func(context.Context) ([]Device, error) {
		return []Device{{Index: 0, Backend: podA + "/instance/conn", PodID: podA, PID: 100}}, nil
	}

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(report.Skipped) != 1 || report.Skipped[0].Reason != ReasonAlreadyDisconnected || report.Skipped[0].Index != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.Matched != 1 || len(report.Disconnected) != 0 || len(report.Failed) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestCleanupBackendReadErrorIsFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "nbd0", "backend"), 0o755); err != nil {
		t.Fatalf("mkdir backend dir: %v", err)
	}

	m := New(WithSysBlockDir(dir), WithDisconnect(func(context.Context, uint32) error {
		t.Fatal("disconnect must not be called when the backend is unreadable")

		return nil
	}))
	m.scanFn = func(context.Context) ([]Device, error) {
		return []Device{{Index: 0, Backend: podA + "/instance/conn", PodID: podA, PID: 100}}, nil
	}

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(report.Failed) != 1 || report.Failed[0].Index != 0 || report.Failed[0].Err == nil {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(report.Skipped) != 0 || len(report.Disconnected) != 0 || report.Err() == nil {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestCleanupPIDReadErrorIsFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 100, 512)
	writeFile(t, filepath.Join(dir, "nbd0", "pid"), "not-a-pid\n")

	m := New(WithSysBlockDir(dir), WithDisconnect(func(context.Context, uint32) error {
		t.Fatal("disconnect must not be called when the pid is unreadable")

		return nil
	}))
	m.scanFn = func(context.Context) ([]Device, error) {
		return []Device{{Index: 0, Backend: podA + "/instance/conn", PodID: podA, PID: 100}}, nil
	}

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(report.Failed) != 1 || report.Failed[0].Index != 0 || report.Failed[0].Err == nil {
		t.Fatalf("unexpected report: %+v", report)
	}
	if len(report.Skipped) != 0 || len(report.Disconnected) != 0 || report.Err() == nil {
		t.Fatalf("unexpected report: %+v", report)
	}
}

func TestCleanupTreatsReusedDeviceAsDisconnected(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addDevice(t, dir, "nbd0", podA+"/instance/conn", 100, 512)

	m := New(
		WithSysBlockDir(dir),
		WithFreeTimeout(100*time.Millisecond),
		WithPollInterval(5*time.Millisecond),
		WithDisconnect(func(_ context.Context, index uint32) error {
			// Our connection is gone and nbd0 is immediately reused by another Pod.
			writeFile(t, filepath.Join(dir, "nbd0", "backend"), podB+"/instance/conn-b\n")
			writeFile(t, filepath.Join(dir, "nbd0", "pid"), "200\n")

			return nil
		}),
	)

	report, err := m.Cleanup(context.Background(), []string{podA})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if len(report.Disconnected) != 1 || report.Disconnected[0].Index != 0 || len(report.Failed) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	backend, err := os.ReadFile(filepath.Join(dir, "nbd0", "backend"))
	if err != nil {
		t.Fatalf("read reused backend: %v", err)
	}
	if strings.TrimSpace(string(backend)) != podB+"/instance/conn-b" {
		t.Fatalf("reused backend was modified: %q", backend)
	}
}
