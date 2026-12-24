package socket

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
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

// inotifyInstances counts the inotify instances this process holds.
func inotifyInstances(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	n := 0
	for _, e := range entries {
		if link, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && link == "anon_inode:inotify" {
			n++
		}
	}

	return n
}

// Waits running at the same time, in several directories, take one instance of the per-user limit between them.
func TestWaitsShareOneInotifyInstance(t *testing.T) {
	t.Setenv("E2B_VMM_DIRECT_HELPER", "1")
	const waits = 300
	dirs := []string{t.TempDir(), t.TempDir()}
	errs := make(chan error, waits)
	path := func(i int) string { return filepath.Join(dirs[i%len(dirs)], fmt.Sprintf("fc-%d.sock", i)) }
	for i := range waits {
		go func() {
			done, err := waitInotify(t.Context(), path(i))
			if !done {
				err = errors.New("fell back to polling")
			}
			errs <- err
		}()
	}
	require.Never(t, func() bool { return len(errs) > 0 || inotifyInstances(t) > 1 }, 100*time.Millisecond, 10*time.Millisecond)
	for i := range waits {
		require.NoError(t, os.WriteFile(path(i), nil, 0o600))
	}
	for range waits {
		select {
		case err := <-errs:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("a wait did not see its file")
		}
	}
}

// The directory's watch goes with the directory; a file in a new one of the same name is found all the same.
func TestWaitFindsAFileInAReplacedDirectory(t *testing.T) {
	t.Setenv("E2B_VMM_DIRECT_HELPER", "1")
	dir := filepath.Join(t.TempDir(), "d")
	require.NoError(t, os.Mkdir(dir, 0o700))
	path := filepath.Join(dir, "fc.sock")
	found := make(chan error, 1)
	go func() { found <- Wait(t.Context(), path) }()
	time.Sleep(30 * time.Millisecond)
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	select {
	case err := <-found:
		require.NoError(t, err)
	case <-time.After(5 * recheckInterval):
		t.Fatal("the file was not found")
	}
}

// Once reading the events has failed, the waits under way and the later ones report it, and Wait polls.
func TestWatcherReportsAFailedRead(t *testing.T) {
	t.Parallel()
	r, closeToFail, err := os.Pipe()
	require.NoError(t, err)
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Skipf("no inotify instance left: %v", err)
	}
	defer unix.Close(fd)
	w := &watcher{fd: fd, changed: make(chan struct{})}
	go w.read(r)
	path := filepath.Join(t.TempDir(), "fc.sock")
	waited := make(chan error, 1)
	go func() { waited <- w.wait(t.Context(), path) }()
	require.Never(t, func() bool { return len(waited) > 0 }, 50*time.Millisecond, 10*time.Millisecond)
	require.NoError(t, closeToFail.Close())
	require.ErrorIs(t, <-waited, errNoNotify)
	require.ErrorIs(t, w.wait(t.Context(), path), errNoNotify)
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
