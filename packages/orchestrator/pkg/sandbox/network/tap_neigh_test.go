package network

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTapNeighSysctls(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		retransTimeMs int
		probes        int
		linux419      bool
		want          []neighSysctl
	}{
		{
			name:          "probe counts are raised before the interval is shortened",
			retransTimeMs: 10,
			probes:        190,
			want: []neighSysctl{
				{name: "mcast_solicit", value: "190"},
				{name: "ucast_solicit", value: "190"},
				{name: "retrans_time_ms", value: "10"},
			},
		},
		{
			name:          "zero interval keeps kernel defaults",
			retransTimeMs: 0,
			probes:        190,
		},
		{
			name:          "zero probes keeps kernel defaults",
			retransTimeMs: 10,
			probes:        0,
		},
		{
			name:          "negative values keep kernel defaults",
			retransTimeMs: -1,
			probes:        -1,
		},
		{
			name:          "linux 4.19 rescales probes to the 500ms retransmit floor",
			retransTimeMs: 10,
			probes:        190,
			linux419:      true,
			want: []neighSysctl{
				{name: "mcast_solicit", value: "4"},
				{name: "ucast_solicit", value: "4"},
				{name: "retrans_time_ms", value: "10"},
			},
		},
		{
			name:          "linux 4.19 keeps probes when the interval is not below the floor",
			retransTimeMs: 1000,
			probes:        3,
			linux419:      true,
			want: []neighSysctl{
				{name: "mcast_solicit", value: "3"},
				{name: "ucast_solicit", value: "3"},
				{name: "retrans_time_ms", value: "1000"},
			},
		},
		{
			name:          "linux 4.19 disables all tuning when retransTimeMs is zero",
			retransTimeMs: 0,
			probes:        190,
			linux419:      true,
		},
		{
			name:          "linux 4.19 disables all tuning when probes is zero",
			retransTimeMs: 10,
			probes:        0,
			linux419:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, tapNeighSysctls(tt.retransTimeMs, tt.probes, tt.linux419))
		})
	}
}

func TestLinux419Probes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		retransTimeMs int
		probes        int
		want          int
	}{
		{retransTimeMs: 10, probes: 190, want: 4},
		{retransTimeMs: 100, probes: 30, want: 6},
		{retransTimeMs: 250, probes: 4, want: 2},
		{retransTimeMs: 499, probes: 1, want: 1},
		{retransTimeMs: 500, probes: 3, want: 3},
		{retransTimeMs: 1000, probes: 3, want: 3},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, linux419Probes(tt.retransTimeMs, tt.probes), "retrans %dms x %d probes", tt.retransTimeMs, tt.probes)
	}
}

// kernelDefaults fakes the initial contents of /proc/sys/net/ipv4/neigh/<dev>
// in a temporary directory.
func kernelDefaults(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	for name, value := range map[string]string{
		"mcast_solicit":   "3\n",
		"ucast_solicit":   "3\n",
		"retrans_time_ms": "1000\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644))
	}

	return dir
}

func writeFile(path, value string) error {
	return os.WriteFile(path, []byte(value), 0o644)
}

func readSysctl(t *testing.T, dir, name string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)

	return string(data)
}

func TestApplyNeighSysctls(t *testing.T) {
	t.Parallel()

	dir := kernelDefaults(t)

	require.NoError(t, applyNeighSysctls(dir, tapNeighSysctls(10, 190, false), writeFile))

	assert.Equal(t, "190", readSysctl(t, dir, "mcast_solicit"))
	assert.Equal(t, "190", readSysctl(t, dir, "ucast_solicit"))
	assert.Equal(t, "10", readSysctl(t, dir, "retrans_time_ms"))
}

func TestApplyNeighSysctlsLinux419(t *testing.T) {
	t.Parallel()

	dir := kernelDefaults(t)

	require.NoError(t, applyNeighSysctls(dir, tapNeighSysctls(10, 190, true), writeFile))

	assert.Equal(t, "4", readSysctl(t, dir, "mcast_solicit"))
	assert.Equal(t, "4", readSysctl(t, dir, "ucast_solicit"))
	assert.Equal(t, "10", readSysctl(t, dir, "retrans_time_ms"))
}

func TestApplyNeighSysctlsRestoresOnFailure(t *testing.T) {
	t.Parallel()

	dir := kernelDefaults(t)
	errReadOnly := errors.New("read-only file system")

	err := applyNeighSysctls(dir, tapNeighSysctls(10, 190, false), func(path, value string) error {
		// The last step fails: the probe counts are raised, the interval is not shortened.
		if filepath.Base(path) == "retrans_time_ms" {
			return errReadOnly
		}

		return writeFile(path, value)
	})

	require.ErrorIs(t, err, errReadOnly)
	assert.Equal(t, "3", readSysctl(t, dir, "mcast_solicit"))
	assert.Equal(t, "3", readSysctl(t, dir, "ucast_solicit"))
	assert.Equal(t, "1000\n", readSysctl(t, dir, "retrans_time_ms"))
}

func TestApplyNeighSysctlsMissingDevice(t *testing.T) {
	t.Parallel()

	err := applyNeighSysctls(filepath.Join(t.TempDir(), "tap0"), tapNeighSysctls(10, 190, false), writeFile)

	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestParseConfigTapNeighDefaults(t *testing.T) {
	t.Parallel()

	config, err := ParseConfig()
	require.NoError(t, err)

	assert.Equal(t, 10, config.TapNeighRetransTimeMs)
	assert.Equal(t, 190, config.TapNeighProbes)
}

// TestSlotFlushGuestNeighborSyncsWithImmediateReturnAndReuse verifies that an
// in-flight neighbor flush from a departing sandbox blocks immediate slot
// return (returnDelay=0, e.g. E2B_THROWAWAY_SLOT_RETURN_NOW) until it exits,
// and that a delayed flush captured under the departed sandbox's lease
// generation cannot touch the slot after it is reused by the next sandbox.
func TestSlotFlushGuestNeighborSyncsWithImmediateReturnAndReuse(t *testing.T) {
	t.Parallel()

	slot, err := NewSlot("slot-lease-test", 1, Config{}, NewNoopEgressProxy())
	require.NoError(t, err)

	entered := make(chan struct{})
	release := make(chan struct{})
	var flushCalls atomic.Int32
	flushFn := func() error {
		if flushCalls.Add(1) == 1 {
			close(entered)
			<-release
		}

		return nil
	}

	pool := &Pool{
		reusedSlots: make(chan *Slot, 1),
		done:        make(chan struct{}),
	}

	leaseA := slot.LeaseGeneration()
	hookADone := make(chan error, 1)
	go func() {
		hookADone <- slot.flushGuestNeighborForLease(leaseA, flushFn)
	}()

	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("in-flight flush did not start")
	}

	// Simulate request cancel followed by immediate slot return (returnDelay=0).
	returnDone := make(chan error, 1)
	go func() {
		returnDone <- pool.returnSlot(t.Context(), slot, func(context.Context, string) {}, 0)
	}()

	// Slot return must wait for the in-flight flush before recycling.
	select {
	case err := <-returnDone:
		t.Fatalf("returnSlot finished while in-flight flush was still running: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-hookADone)
	require.NoError(t, <-returnDone)

	// Reused slot is now leased to sandbox B with a new generation.
	reused := <-pool.reusedSlots
	require.Same(t, slot, reused)
	leaseB := reused.LeaseGeneration()
	require.NotEqual(t, leaseA, leaseB)

	// A stale late hook from sandbox A must be ignored and never flush sandbox B.
	require.NoError(t, reused.flushGuestNeighborForLease(leaseA, flushFn))
	assert.EqualValues(t, 1, flushCalls.Load(), "stale lease must not flush reused slot")

	// Sandbox B's own hook executes normally.
	require.NoError(t, reused.flushGuestNeighborForLease(leaseB, flushFn))
	assert.EqualValues(t, 2, flushCalls.Load(), "active lease must flush slot")
}
