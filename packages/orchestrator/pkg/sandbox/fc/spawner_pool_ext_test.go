//go:build linux

package fc

import (
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// fakeSpawnerClient is a client on a socket pair, with no process behind it.
func fakeSpawnerClient(t *testing.T) *spawnerClient {
	t.Helper()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	peer := os.NewFile(uintptr(fds[1]), "peer")
	ours := os.NewFile(uintptr(fds[0]), "ours")
	c, err := net.FileConn(ours)
	ours.Close()
	require.NoError(t, err)
	s := newSpawnerClient(c.(*net.UnixConn))
	s.started = time.Now()
	t.Cleanup(func() {
		s.conn.Close()
		peer.Close()
	})

	return s
}

// withFakeSpawners runs the pool on clients from start, with a short backoff,
// and puts everything back after the test.
func withFakeSpawners(t *testing.T, places int, start func() (*spawnerClient, error)) {
	t.Helper()

	spawner.mu.Lock()
	savedSlots := spawner.slots
	spawner.slots = nil
	spawner.mu.Unlock()
	savedStart, savedBase, savedN := startSpawnerFunc, spawnerRestartBase, fcSpawners
	startSpawnerFunc, spawnerRestartBase, fcSpawners = start, 100*time.Millisecond, places
	t.Cleanup(func() {
		spawner.mu.Lock()
		spawner.slots = savedSlots
		spawner.mu.Unlock()
		startSpawnerFunc, spawnerRestartBase, fcSpawners = savedStart, savedBase, savedN
	})
}

func TestSpawnerIsStartedAgainAfterABackoff(t *testing.T) {
	starts := 0
	withFakeSpawners(t, 1, func() (*spawnerClient, error) {
		starts++

		return fakeSpawnerClient(t), nil
	})

	first, err := getSpawner()
	require.NoError(t, err)
	again, err := getSpawner()
	require.NoError(t, err)
	require.Same(t, first, again)
	require.Equal(t, 1, starts)
	require.Equal(t, int64(1), liveSpawners())

	first.fail(errors.New("fc spawner exited: signal: killed"))
	_, err = getSpawner()
	require.ErrorIs(t, err, errSpawnerGone, "within the backoff the start falls back")
	require.Equal(t, "gone", spawnerFallbackReason(err))
	require.Equal(t, 1, starts)
	require.Zero(t, liveSpawners())

	time.Sleep(150 * time.Millisecond)
	second, err := getSpawner()
	require.NoError(t, err)
	require.NotSame(t, first, second)
	require.Equal(t, 2, starts)
}

func TestSpawnerStartFailureIsRetriedAfterABackoff(t *testing.T) {
	starts := 0
	withFakeSpawners(t, 1, func() (*spawnerClient, error) {
		starts++
		if starts == 1 {
			return nil, fmt.Errorf("start fc spawner: %w", unix.EAGAIN)
		}

		return fakeSpawnerClient(t), nil
	})

	_, err := getSpawner()
	require.ErrorIs(t, err, unix.EAGAIN)
	_, err = getSpawner()
	require.Error(t, err)
	require.Equal(t, 1, starts, "not started again within the backoff")

	time.Sleep(150 * time.Millisecond)
	_, err = getSpawner()
	require.NoError(t, err, "a failed start is not cached for good")
	require.Equal(t, 2, starts)
}

func TestSpawnerTurnPassesOverAGoneSpawner(t *testing.T) {
	var made []*spawnerClient
	withFakeSpawners(t, 2, func() (*spawnerClient, error) {
		c := fakeSpawnerClient(t)
		made = append(made, c)

		return c, nil
	})

	a, err := getSpawner()
	require.NoError(t, err)
	b, err := getSpawner()
	require.NoError(t, err)
	require.NotSame(t, a, b)

	a.kill("did not take a request")
	for range 6 {
		c, err := getSpawner()
		require.NoError(t, err)
		require.Same(t, b, c, "the gone spawner is passed over")
	}
	require.Len(t, made, 2)
	require.Equal(t, int64(1), liveSpawners())
}

func TestSpawnerFallbackReason(t *testing.T) {
	require.Equal(t, "stuck", spawnerFallbackReason(fmt.Errorf("fc spawner request: %w", os.ErrDeadlineExceeded)))
	require.Equal(t, "request", spawnerFallbackReason(fmt.Errorf("%w: 17 descriptors", errSpawnerRequest)))
	require.Equal(t, "gone", spawnerFallbackReason(errSpawnerGone))
	require.Equal(t, "unavailable", spawnerFallbackReason(errors.New("start fc spawner: fork/exec")))
	require.Equal(t, time.Second, spawnerBackoff(1))
	require.Equal(t, spawnerRestartMax, spawnerBackoff(30))
}
