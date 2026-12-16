package socket

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWaitInotify(t *testing.T) {
	t.Setenv("E2B_VMM_DIRECT_HELPER", "1")
	path := filepath.Join(t.TempDir(), "fc.sock")
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.WriteFile(path, nil, 0o600)
	}()
	start := time.Now()
	require.NoError(t, Wait(context.Background(), path))
	require.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond)
	// An existing file, checked without a clock: on a loaded machine even an immediate return can take longer than one
	// poll interval.
	done, err := waitInotify(context.Background(), path)
	require.True(t, done, "inotify could not be used")
	require.NoError(t, err)
	// A missing directory falls back to polling.
	t.Setenv("SOCKET_WAIT_TIMEOUT_SECONDS", "1")
	require.Error(t, Wait(context.Background(), filepath.Join(t.TempDir(), "missing", "fc.sock")))
}

func TestWaitStopsWhenCancelled(t *testing.T) {
	for _, on := range []string{"", "1"} {
		t.Run("E2B_VMM_DIRECT_HELPER="+on, func(t *testing.T) {
			t.Setenv("E2B_VMM_DIRECT_HELPER", on)
			path := filepath.Join(t.TempDir(), "fc.sock")
			ctx, cancel := context.WithCancelCause(context.Background())
			exited := errors.New("fc process exited")
			go func() {
				time.Sleep(30 * time.Millisecond)
				cancel(exited)
			}()
			start := time.Now()
			err := Wait(ctx, path)
			require.ErrorIs(t, err, exited)
			require.Less(t, time.Since(start), time.Second)
		})
	}
}

func TestWaitIgnoresCallerDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fc.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.WriteFile(path, nil, 0o600)
	}()
	require.NoError(t, Wait(ctx, path))
}

func TestWaitUsesTheDefaultForABadTimeout(t *testing.T) {
	// 9223372037 s overflows a time.Duration.
	for _, v := range []string{"300s", "0", "-1", "9223372037"} {
		t.Setenv("SOCKET_WAIT_TIMEOUT_SECONDS", v)
		path := filepath.Join(t.TempDir(), "fc.sock")
		go func() {
			time.Sleep(30 * time.Millisecond)
			_ = os.WriteFile(path, nil, 0o600)
		}()
		require.NoError(t, Wait(context.Background(), path), v)
	}
}
