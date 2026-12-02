//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
)

func optionsOf(opts ...ResumeOption) *resumeOptions {
	var o resumeOptions
	for _, opt := range opts {
		opt(&o)
	}

	return &o
}

//nolint:paralleltest // reads the package's harvestFaultOnly
func TestHarvestFaultOnlyOffByDefault(t *testing.T) {
	require.False(t, harvestFaultOnly)
	require.True(t, optionsOf().copiesPrefetchLists())
	require.True(t, optionsOf(ThrowawayResumeOptions()...).copiesPrefetchLists())
}

//nolint:paralleltest // replaces the package's harvestFaultOnly
func TestHarvestFaultOnlySkipsTheThrowawayOnly(t *testing.T) {
	old := harvestFaultOnly
	harvestFaultOnly = true
	t.Cleanup(func() { harvestFaultOnly = old })
	require.False(t, optionsOf(ThrowawayResumeOptions()...).copiesPrefetchLists())
	require.False(t, optionsOf(WithoutLiveRegistration()).copiesPrefetchLists())
	require.True(t, optionsOf().copiesPrefetchLists())
	require.True(t, optionsOf(WithDenyEgress()).copiesPrefetchLists())
	require.True(t, optionsOf(WithNodeMirror(true)).copiesPrefetchLists())
}

func TestResumeMemoryMode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		memfd, wantMinor, minor bool
		privateBecause          string
		mode, reason            string
	}{
		{true, true, true, "flags", "memfd-minor", ""},
		{true, true, false, "flags", "memfd-copy", "minor-busy"},
		{true, false, false, "flags", "memfd-copy", "flags"},
		{false, false, false, "flags", "private", "flags"},
		{false, true, false, "firecracker", "private", "firecracker"},
	} {
		mode, reason := resumeMemoryMode(tc.memfd, tc.wantMinor, tc.minor, tc.privateBecause)
		assert.Equal(t, tc.mode, mode, "%+v", tc)
		assert.Equal(t, tc.reason, reason, "%+v", tc)
	}
}

//nolint:paralleltest // replaces minorMaxStarting
func TestMinorAllowed(t *testing.T) {
	saved := minorMaxStarting
	t.Cleanup(func() { minorMaxStarting = saved })
	minorMaxStarting = 1
	assert.True(t, minorAllowed(1), "a lone resume uses minor faults")
	assert.False(t, minorAllowed(2), "a resume with another one in flight copies")
	minorMaxStarting = 4
	assert.True(t, minorAllowed(4))
	assert.False(t, minorAllowed(5))
	minorMaxStarting = 0
	assert.True(t, minorAllowed(100), "0 removes the limit")
}

func TestParseFCStartRetries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value string
		want  int
	}{
		{"", defaultFCStartRetries},
		{"  ", defaultFCStartRetries},
		{"0", 0},
		{"1", 1},
		{" 3 ", 3},
		{"5", maxFCStartRetries},
		{"6", maxFCStartRetries},
		{"100", maxFCStartRetries},
		{"off", 0},
		{"OFF", 0},
		{" False ", 0},
		{"no", 0},
		{"on", defaultFCStartRetries},
		{"-1", defaultFCStartRetries},
		{"1.5", defaultFCStartRetries},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.value), func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, parseFCStartRetries(tt.value))
		})
	}
}

// startExitErr is what a resume returns when its Firecracker panicked during start.
func startExitErr() error {
	return fmt.Errorf("failed to start FC: %w", errors.Join(
		errors.New("error setting fc metrics: read: connection reset by peer"),
		&fc.StartExitError{Output: "Firecracker panicked at api_server_adapter.rs: API thread spawn failed."},
	))
}

// fakeStart returns a start failing with errs in turn and then succeeding, and the attempts it saw.
func fakeStart(t *testing.T, errs ...error) (func(context.Context, int) (*Sandbox, error), *[]int) {
	t.Helper()
	var attempts []int
	running := false

	return func(_ context.Context, attempt int) (*Sandbox, error) {
		require.False(t, running, "attempts overlap")
		running = true
		defer func() { running = false }()
		attempts = append(attempts, attempt)
		if attempt < len(errs) {
			return nil, errs[attempt]
		}

		return &Sandbox{}, nil
	}, &attempts
}

func TestRetryFCStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		retries  int
		canceled bool
		errs     []error
		attempts []int
	}{
		{"retries a start exit", 1, false, []error{startExitErr()}, []int{0, 1}},
		{"is bounded", 2, false, []error{startExitErr(), startExitErr(), startExitErr(), startExitErr()}, []int{0, 1, 2}},
		{"disabled", 0, false, []error{startExitErr()}, []int{0}},
		{"stops when the context is done", 1, true, []error{startExitErr()}, []int{0}},
		{"keeps a socket wait error", 3, false, []error{errors.New("failed to start FC: error waiting for fc socket: context canceled")}, []int{0}},
		{"keeps a deadline", 3, false, []error{fmt.Errorf("failed to start FC: %w", context.DeadlineExceeded)}, []int{0}},
		{"keeps a slot error", 3, false, []error{errors.New("failed to get network slot")}, []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			start, attempts := fakeStart(t, tc.errs...)
			sbx, err := retryFCStart(ctx, "sbx", tc.retries, start)
			assert.Equal(t, tc.attempts, *attempts)
			if len(tc.attempts) > len(tc.errs) {
				require.NoError(t, err)
				assert.NotNil(t, sbx)

				return
			}
			assert.Nil(t, sbx)
			require.ErrorIs(t, err, tc.errs[len(tc.attempts)-1])
		})
	}
}

func TestRetryFCStartBacksOff(t *testing.T) {
	t.Parallel()
	start, attempts := fakeStart(t, startExitErr(), startExitErr())
	begin := time.Now()
	_, err := retryFCStart(t.Context(), "sbx", 2, start)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 2}, *attempts)
	// At least half of 20 ms, then half of 40 ms.
	assert.GreaterOrEqual(t, time.Since(begin), 30*time.Millisecond)
	for attempt := range 12 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		begin := time.Now()
		require.True(t, waitFCStartRetry(ctx, attempt))
		assert.LessOrEqual(t, time.Since(begin), fcStartRetryBackoffMax+100*time.Millisecond, "attempt %d", attempt)
		cancel()
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.False(t, waitFCStartRetry(ctx, 0))
}
