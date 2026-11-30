//go:build linux

package fc

import (
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The waiter returns only after the child exited, and leaves it for the
// reaping wait, which then reports the real exit status.
func TestAwaitExitNetpollReturnsAfterExitAndLeavesChildUnreaped(t *testing.T) {
	cmd := exec.Command("sleep", "0.2")
	require.NoError(t, cmd.Start())

	start := time.Now()
	done := make(chan struct{})
	go func() {
		awaitExitNetpoll(cmd.Process.Pid)
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("returned while the child was still running")
	case <-time.After(50 * time.Millisecond):
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after the child exited")
	}
	assert.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond)

	// Still a zombie: the pidfd wait without WNOWAIT can reap it.
	fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
	require.NoError(t, err)
	assert.True(t, pidfdExited(fd))
	unix.Close(fd)

	require.NoError(t, cmd.Wait())
	assert.True(t, cmd.ProcessState.Exited())
	assert.Equal(t, 0, cmd.ProcessState.ExitCode())
}

func TestAwaitExitNetpollKeepsExitStatus(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 3")
	require.NoError(t, cmd.Start())

	awaitExitNetpoll(cmd.Process.Pid)

	err := cmd.Wait()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())
}

func TestAwaitExitNetpollKilled(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())

	done := make(chan struct{})
	go func() {
		awaitExitNetpoll(cmd.Process.Pid)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, cmd.Process.Kill())

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after the child was killed")
	}
	require.Error(t, cmd.Wait())
	ws, ok := cmd.ProcessState.Sys().(interface{ Signaled() bool })
	require.True(t, ok)
	assert.True(t, ws.Signaled())
}

// A pid that is not a child (or gone) makes it return at once.
func TestAwaitExitNetpollNoProcess(t *testing.T) {
	done := make(chan struct{})
	go func() {
		awaitExitNetpoll(1 << 30)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked on a pid that does not exist")
	}
}

func TestPidfdExitedRunningChild(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
	require.NoError(t, err)
	defer unix.Close(fd)
	assert.False(t, pidfdExited(fd))
}

// With the switch on, configure's exit waiter still notices a Firecracker
// that dies before its socket exists. Not parallel: it flips the package
// switch while no parallel test runs.
func TestConfigureExitNetpollKilledBeforeSocket(t *testing.T) {
	exitNetpoll = true
	defer func() { exitNetpoll = false }()

	TestConfigureReturnsWhenFirecrackerIsKilled(t)
}

// With the switch on, the exit is still recorded with the real status.
func TestConfigureExitNetpollRecordsExit(t *testing.T) {
	exitNetpoll = true
	defer func() { exitNetpoll = false }()

	p := newStartTestProcess(t, "exit 7")
	err := configureWithin(t, t.Context(), p)
	require.Error(t, err)

	select {
	case <-p.exit.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("exit was not recorded")
	}
	require.NotNil(t, p.processState())
	assert.Equal(t, 7, p.processState().ExitCode())
}
