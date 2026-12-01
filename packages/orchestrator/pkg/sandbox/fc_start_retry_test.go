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

func TestParseFCStartRetries(t *testing.T) {
	t.Parallel()

	const (
		invalid = "invalid E2B_FC_START_RETRIES, using the default"
		capped  = "E2B_FC_START_RETRIES above the maximum, using the maximum"
	)

	tests := []struct {
		value    string
		want     int
		wantNote string
	}{
		{"", defaultFCStartRetries, ""},
		{"  ", defaultFCStartRetries, ""},
		{"0", 0, ""},
		{"1", 1, ""},
		{" 3 ", 3, ""},
		{"5", maxFCStartRetries, ""},
		{"6", maxFCStartRetries, capped},
		{"100", maxFCStartRetries, capped},
		{"off", 0, ""},
		{"OFF", 0, ""},
		{" False ", 0, ""},
		{"no", 0, ""},
		{"on", defaultFCStartRetries, invalid},
		{"-1", defaultFCStartRetries, invalid},
		{"1.5", defaultFCStartRetries, invalid},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%q", tt.value), func(t *testing.T) {
			t.Parallel()

			got, note := parseFCStartRetries(tt.value)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantNote, note)
		})
	}
}

// startExitErr is what a resume returns when its Firecracker panicked during
// start: the start exit joined into the error of the failed step.
func startExitErr() error {
	return fmt.Errorf("failed to start FC: %w", errors.Join(
		errors.New("error setting fc metrics: read: connection reset by peer"),
		&fc.StartExitError{Output: "Firecracker panicked at api_server_adapter.rs: API thread spawn failed."},
	))
}

// fakeStart returns a start function failing with the given errors in turn and
// then succeeding, and the attempts it saw. It fails the test if an attempt
// starts before the previous one returned.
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

func TestRetryFCStartRetriesStartExit(t *testing.T) {
	t.Parallel()

	start, attempts := fakeStart(t, startExitErr())

	sbx, err := retryFCStart(t.Context(), "sbx", 1, start)
	require.NoError(t, err)
	assert.NotNil(t, sbx)
	assert.Equal(t, []int{0, 1}, *attempts)
}

func TestRetryFCStartIsBounded(t *testing.T) {
	t.Parallel()

	start, attempts := fakeStart(t, startExitErr(), startExitErr(), startExitErr(), startExitErr())

	sbx, err := retryFCStart(t.Context(), "sbx", 2, start)
	assert.Nil(t, sbx)

	var startExit *fc.StartExitError
	require.ErrorAs(t, err, &startExit)
	assert.Equal(t, []int{0, 1, 2}, *attempts)
}

func TestRetryFCStartDisabled(t *testing.T) {
	t.Parallel()

	start, attempts := fakeStart(t, startExitErr())

	_, err := retryFCStart(t.Context(), "sbx", 0, start)
	require.Error(t, err)
	assert.Equal(t, []int{0}, *attempts)
}

func TestRetryFCStartKeepsOtherErrors(t *testing.T) {
	t.Parallel()

	for _, failure := range []error{
		errors.New("failed to start FC: error waiting for fc socket: context canceled"),
		fmt.Errorf("failed to start FC: %w", context.DeadlineExceeded),
		errors.New("failed to get network slot"),
	} {
		start, attempts := fakeStart(t, failure)

		_, err := retryFCStart(t.Context(), "sbx", 3, start)
		require.ErrorIs(t, err, failure)
		assert.Equal(t, []int{0}, *attempts)
	}
}

func TestRetryFCStartStopsWhenContextIsDone(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	start, attempts := fakeStart(t, startExitErr())

	_, err := retryFCStart(ctx, "sbx", 1, start)
	require.Error(t, err)
	assert.Equal(t, []int{0}, *attempts)
}

// A retry waits a random backoff first, bounded, and gives up when ctx ends
// during the wait.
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
