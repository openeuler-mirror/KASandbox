//go:build linux

package network

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// stopTestKeeper installs a keeper process running script, which gets the keeper's socket as fd 3, and restores the
// keeper state at the end of the test.
func stopTestKeeper(t *testing.T, script string) *tapKeeper {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	parent := os.NewFile(uintptr(fds[0]), "tap-keeper")
	child := os.NewFile(uintptr(fds[1]), "tap-keeper-peer")
	cmd := exec.CommandContext(t.Context(), "sh", "-c", script)
	cmd.ExtraFiles = []*os.File{child}
	require.NoError(t, cmd.Start())
	child.Close()
	k := &tapKeeper{conn: parent, proc: cmd.Process, exited: make(chan struct{})}
	k.alive.Store(true)
	go func() {
		_ = cmd.Wait()
		close(k.exited)
	}()
	savedKeeper, savedHelper := keeper.Load(), keeperRestart.helper.Load()
	helper := "vmm-netns-exec"
	keeperRestart.helper.Store(&helper)
	keeper.Store(k)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		keeper.Store(savedKeeper)
		keeperRestart.helper.Store(savedHelper)
		keeperStopping.Store(false)
	})

	return k
}

//nolint:paralleltest // replaces the package's keeper
func TestStopTapKeeperWaitsForItToExit(t *testing.T) {
	// Like the keeper, the script ends once the orchestrator's end of the socket is closed.
	k := stopTestKeeper(t, "cat <&3 >/dev/null")
	require.NoError(t, StopTapKeeper(t.Context()))
	select {
	case <-k.exited:
	default:
		t.Fatal("the keeper was not waited for")
	}
	require.Nil(t, keeperRestart.helper.Load())
	require.Nil(t, restartKeeper(k), "no keeper is started after the stop")
}

//nolint:paralleltest // replaces the package's keeper
func TestStopTapKeeperKillsOneThatStays(t *testing.T) {
	k := stopTestKeeper(t, "exec sleep 30")
	saved := keeperStopTimeout
	keeperStopTimeout = 200 * time.Millisecond
	t.Cleanup(func() { keeperStopTimeout = saved })
	err := StopTapKeeper(t.Context())
	require.ErrorContains(t, err, "did not exit")
	select {
	case <-k.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the keeper that stayed was not killed")
	}
}
