//go:build linux

package vmm

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// reopenSpawners undoes CloseSpawners at the end of a test.
func reopenSpawners(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		spawner.mu.Lock()
		spawner.closed = false
		spawner.mu.Unlock()
	})
}

//nolint:paralleltest // replaces the package's spawners
func TestSpawnerOutputIsNotOurStdout(t *testing.T) {
	withSpawners(t, 1, startSpawner)
	reopenSpawners(t)
	s, err := getSpawner()
	require.NoError(t, err)
	ours, err := os.Readlink("/proc/self/fd/1")
	require.NoError(t, err)
	for _, fd := range []string{"1", "2"} {
		theirs, err := os.Readlink("/proc/" + strconv.Itoa(s.proc.Pid) + "/fd/" + fd)
		require.NoError(t, err)
		require.NotEqual(t, ours, theirs, "the spawner's fd %s is not the orchestrator's stdout", fd)
		require.Regexp(t, `^pipe:`, theirs)
	}
	require.NoError(t, CloseSpawners(t.Context()))
}

//nolint:paralleltest // replaces the package's spawners
func TestCloseSpawnersWaitsForThemToExit(t *testing.T) {
	withSpawners(t, 2, startSpawner)
	reopenSpawners(t)
	a, err := getSpawner()
	require.NoError(t, err)
	b, err := getSpawner()
	require.NoError(t, err)
	require.NotSame(t, a, b)
	start := time.Now()
	require.NoError(t, CloseSpawners(t.Context()))
	require.Less(t, time.Since(start), spawnerCloseTimeout, "they exit on their own once the socket is closed")
	for _, c := range []*spawnerClient{a, b} {
		select {
		case <-c.exited:
		default:
			t.Fatalf("spawner %d not waited for", c.proc.Pid)
		}
		require.ErrorIs(t, c.proc.Signal(syscall.Signal(0)), os.ErrProcessDone)
	}
	_, err = getSpawner()
	require.ErrorIs(t, err, errSpawnerGone, "no spawner is started after the close")
}

//nolint:paralleltest // replaces the package's spawners
func TestCloseSpawnersKillsOneThatStays(t *testing.T) {
	sleeper := exec.CommandContext(t.Context(), "sleep", "30")
	require.NoError(t, sleeper.Start())
	c, _ := fakeSpawnerClient(t)
	c.proc, c.exited = sleeper.Process, make(chan struct{})
	go func() {
		_ = sleeper.Wait()
		close(c.exited)
	}()
	withSpawners(t, 1, func() (*spawnerClient, error) { return c, nil })
	reopenSpawners(t)
	saved := spawnerCloseTimeout
	spawnerCloseTimeout = 200 * time.Millisecond
	t.Cleanup(func() { spawnerCloseTimeout = saved })
	got, err := getSpawner()
	require.NoError(t, err)
	require.Same(t, c, got)
	err = CloseSpawners(t.Context())
	require.ErrorContains(t, err, "1 vmm spawners did not exit")
	select {
	case <-c.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the spawner that stayed was not killed")
	}
}
