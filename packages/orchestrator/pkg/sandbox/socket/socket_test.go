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

func TestWaitInotifyReturnsWhenCreated(t *testing.T) {
	t.Setenv("SOCKET_WAIT_MODE", "inotify")
	path := filepath.Join(t.TempDir(), "fc.sock")

	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.WriteFile(path, nil, 0o600)
	}()

	start := time.Now()
	require.NoError(t, Wait(context.Background(), path))
	require.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond)
	require.FileExists(t, path)
}

func TestWaitInotifyExistingFile(t *testing.T) {
	t.Setenv("SOCKET_WAIT_MODE", "inotify")
	path := filepath.Join(t.TempDir(), "fc.sock")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	// The inotify wait itself finds the file, so Wait does not fall back to
	// its poll. Checked without a clock: on a loaded machine even an
	// immediate return can take longer than one poll interval.
	done, err := waitInotify(context.Background(), path)
	require.True(t, done, "inotify could not be used")
	require.NoError(t, err)
	require.NoError(t, Wait(context.Background(), path))
}

func TestWaitInotifyMissingDirFallsBack(t *testing.T) {
	t.Setenv("SOCKET_WAIT_MODE", "inotify")
	t.Setenv("SOCKET_WAIT_TIMEOUT_SECONDS", "1")
	path := filepath.Join(t.TempDir(), "missing", "fc.sock")

	require.Error(t, Wait(context.Background(), path))
}

func TestWaitStopsWhenCancelled(t *testing.T) {
	for _, mode := range []string{"", "inotify"} {
		t.Run("mode="+mode, func(t *testing.T) {
			t.Setenv("SOCKET_WAIT_MODE", mode)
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
	for _, v := range []string{"300s", "0", "-1"} {
		t.Setenv("SOCKET_WAIT_TIMEOUT_SECONDS", v)
		path := filepath.Join(t.TempDir(), "fc.sock")
		require.NoError(t, os.WriteFile(path, nil, 0o600))

		require.NoError(t, Wait(context.Background(), path), v)
	}
}

func TestWaitUsesTheDefaultForATimeoutThatOverflows(t *testing.T) {
	t.Setenv("SOCKET_WAIT_TIMEOUT_SECONDS", "9223372037")
	path := filepath.Join(t.TempDir(), "fc.sock")

	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.WriteFile(path, nil, 0o600)
	}()

	require.NoError(t, Wait(context.Background(), path))
}
