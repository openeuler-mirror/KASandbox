//go:build linux

package vmm

import (
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestAwaitExitNetpollLeavesTheExitToTheWait(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("sh", "-c", "sleep 0.2; exit 3")
	require.NoError(t, cmd.Start())
	fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
	require.NoError(t, err)
	defer unix.Close(fd)
	assert.False(t, pidfdExited(fd))
	start := time.Now()
	done := make(chan struct{})
	go func() {
		awaitExitNetpoll(cmd.Process.Pid)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not return after the child exited")
	}
	assert.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond)
	assert.True(t, pidfdExited(fd))
	// The child is left unreaped, so the wait still gets its exit status.
	var exitErr *exec.ExitError
	require.ErrorAs(t, cmd.Wait(), &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())
	// Without a process to open it returns at once and leaves the exit to the blocking wait.
	awaitExitNetpoll(1 << 30)
}
