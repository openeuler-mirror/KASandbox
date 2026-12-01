//go:build linux

package fc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/cgroup"
	sbxlogger "github.com/e2b-dev/infra/packages/shared/pkg/logger/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func TestProcessStopIsIdempotent(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	cmd := startSetsidCommand(t, ctx, "sleep", "60")
	pid := cmd.Process.Pid

	exit := utils.NewErrorOnce()
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		_ = cmd.Wait()
		exit.SetError(nil)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-waitDone
	})

	p := &Process{
		cmd:         cmd,
		exit:        exit,
		files:       &storage.SandboxFiles{SandboxID: "test"},
		metricsPath: t.TempDir() + "/metrics.fifo",
	}
	require.NoError(t, p.Stop(ctx))
	require.NoError(t, p.Stop(ctx))
}

func TestProcessStopDoesNotSignalProcessGroupAfterLeaderExit(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	childPidPath := filepath.Join(t.TempDir(), "child.pid")
	cmd := startSetsidCommand(t, ctx, "bash", "-c", "sleep 60 & echo $! > \"$1\"", "sh", childPidPath)
	pid := cmd.Process.Pid

	exit := utils.NewErrorOnce()
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		_ = cmd.Wait()
		exit.SetError(nil)
	}()

	var childPid int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(childPidPath)
		if err != nil {
			return false
		}

		childPid, err = strconv.Atoi(strings.TrimSpace(string(data)))

		return err == nil && childPid > 0
	}, time.Second, 10*time.Millisecond)
	t.Cleanup(func() {
		_ = syscall.Kill(childPid, syscall.SIGKILL)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-waitDone
	})

	require.Eventually(t, func() bool {
		select {
		case <-waitDone:
			return true
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond)

	p := &Process{
		cmd:         cmd,
		exit:        exit,
		files:       &storage.SandboxFiles{SandboxID: "test"},
		metricsPath: filepath.Join(t.TempDir(), "metrics.fifo"),
	}
	require.NoError(t, p.Stop(ctx))
	require.NoError(t, syscall.Kill(childPid, 0))
}

// cmd.Wait reaps the process before it records the exit, so Stop can find it
// reaped while Exit is not set yet; it must wait for Exit then as well.
func TestProcessStopWaitsForExitOfReapedProcess(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("true")
	require.NoError(t, cmd.Start())
	_, err := cmd.Process.Wait()
	require.NoError(t, err)

	p := &Process{
		cmd:         cmd,
		exit:        utils.NewErrorOnce(),
		files:       &storage.SandboxFiles{SandboxID: "test"},
		metricsPath: filepath.Join(t.TempDir(), "metrics.fifo"),
	}

	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop(t.Context()) }()

	select {
	case err := <-stopped:
		t.Fatalf("Stop returned before the exit was recorded: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	p.exit.SetError(nil)

	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return once the exit was recorded")
	}
}

// A start that fails before the process runs leaves nothing that records the
// exit, and the sandbox stop waits for Exit after Stop with a context that is
// never canceled: Stop records the exit of a process that never started.
func TestProcessStopRecordsExitOfProcessThatNeverStarted(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		configure bool
		cmd       func(dir string) *exec.Cmd
		fifoDir   func(dir string) string
		startErr  string
	}{
		"cmd.Start fails": {
			configure: true,
			cmd:       func(dir string) *exec.Cmd { return exec.Command(filepath.Join(dir, "missing-firecracker")) },
			fifoDir:   func(dir string) string { return dir },
			startErr:  "error starting fc process",
		},
		"metrics FIFO fails": {
			configure: true,
			cmd:       func(string) *exec.Cmd { return exec.Command("true") },
			fifoDir:   func(dir string) string { return filepath.Join(dir, "missing") },
			startErr:  "error creating fc metrics FIFO",
		},
		// Resume returns before configure when the rootfs symlink fails.
		"never configured": {
			cmd:     func(string) *exec.Cmd { return exec.Command("true") },
			fifoDir: func(dir string) string { return dir },
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			p := &Process{
				cmd:                   tt.cmd(dir),
				closeNetnsFD:          func() {},
				firecrackerSocketPath: filepath.Join(dir, "fc.sock"),
				metricsPath:           filepath.Join(tt.fifoDir(dir), "metrics.fifo"),
				files:                 &storage.SandboxFiles{SandboxID: "test"},
				exit:                  utils.NewErrorOnce(),
			}

			if tt.configure {
				err := p.configure(t.Context(), sbxlogger.SandboxMetadata{}, nil, nil, cgroup.NoCgroupFD)
				require.ErrorContains(t, err, tt.startErr)
			}

			stopped := make(chan error, 1)
			go func() {
				err := p.Stop(context.WithoutCancel(t.Context()))
				<-p.exit.Done()
				stopped <- err
			}()

			select {
			case err := <-stopped:
				require.ErrorContains(t, err, "fc process not started")
			case <-time.After(5 * time.Second):
				t.Fatal("the exit of a process that never started was not recorded")
			}
			require.ErrorContains(t, p.exit.Error(), "fc process not started")
		})
	}
}

func startSetsidCommand(t *testing.T, ctx context.Context, name string, args ...string) *exec.Cmd {
	t.Helper()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, cmd.Start())

	return cmd
}

// countingGate counts the enters and leaves of a restore gate.
type countingGate struct {
	enters, leaves int
}

func (g *countingGate) Enter(context.Context) error {
	g.enters++

	return nil
}

func (g *countingGate) Leave() { g.leaves++ }

// A resume without a gate enters nothing; with one, the function it returns
// leaves that gate.
func TestEnterRestoreGate(t *testing.T) {
	t.Parallel()

	p := &Process{}
	leave, err := p.enterRestoreGate(context.Background())
	require.NoError(t, err)
	leave()

	g := &countingGate{}
	leave, err = p.enterRestoreGate(WithRestoreGate(context.Background(), g))
	require.NoError(t, err)
	require.Equal(t, 1, g.enters)
	require.Zero(t, g.leaves)
	leave()
	require.Equal(t, 1, g.leaves)
}

// endResume leaves the gate once the resume ended, except for a start that
// failed by itself (StartExitError): the start may be retried, and its Enter
// must find the slot still held.
func TestEndResumeLeavesTheGateUnlessTheStartIsRetried(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		err       error
		vmRunning bool
		leaves    int
	}{
		{"resumed", nil, true, 1},
		{"failed after the VM ran", errors.New("envd did not answer"), true, 1},
		{"failed before the VM ran", errors.New("snapshot load refused"), false, 1},
		{"Firecracker exited by itself", fmt.Errorf("start: %w", &StartExitError{Output: "API thread spawn failed"}), false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := &countingGate{}
			err := (&Process{}).endResume(tc.err, tc.vmRunning, g.Leave)
			require.Equal(t, tc.leaves, g.leaves)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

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
