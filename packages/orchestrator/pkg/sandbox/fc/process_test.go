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

func TestProcessStopWaitsForExitOfReapedProcess(t *testing.T) {
	t.Parallel()
	p := newStartTestProcess(t, "true")
	require.NoError(t, p.cmd.Start())
	_, err := p.cmd.Process.Wait()
	require.NoError(t, err)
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

func TestProcessStopRecordsExitOfProcessThatNeverStarted(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		prepare  func(p *Process, dir string)
		startErr string // of configure, not called without one
	}{
		"cmd.Start fails": {
			prepare:  func(p *Process, dir string) { p.cmd = exec.Command(filepath.Join(dir, "missing-firecracker")) },
			startErr: "error starting fc process",
		},
		"metrics FIFO fails": {
			prepare:  func(p *Process, dir string) { p.metricsPath = filepath.Join(dir, "missing", "metrics.fifo") },
			startErr: "error creating fc metrics FIFO",
		},
		// Resume returns before configure when the rootfs symlink fails.
		"never configured": {prepare: func(*Process, string) {}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newStartTestProcess(t, "true")
			tt.prepare(p, t.TempDir())
			if tt.startErr != "" {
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
			leaves := 0
			err := (&Process{}).endResume(tc.err, tc.vmRunning, func() { leaves++ })
			require.Equal(t, tc.leaves, leaves)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestAwaitExitNetpollLeavesTheExitToTheWait(t *testing.T) {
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

func TestConfigureExitNetpoll(t *testing.T) {
	exitNetpoll = true
	defer func() { exitNetpoll = false }()
	p := newStartTestProcess(t, "exit 7")
	require.Error(t, configureWithin(t, t.Context(), p))
	select {
	case <-p.exit.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("exit was not recorded")
	}
	assert.Equal(t, 7, p.processState().ExitCode())
	// Killed after the caller's deadline, before its socket exists: configure still returns.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	require.Error(t, configureWithin(t, ctx, newStartTestProcess(t, "sleep 0.2; kill -KILL $$")))
}

func TestWaitSocketAccepting(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fc.sock")
	// Bound without listening, as Firecracker's API socket is for a moment.
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	defer syscall.Close(fd)
	require.NoError(t, syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	require.Error(t, waitSocketAccepting(ctx, path), "gives up")
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = syscall.Listen(fd, 1)
	}()
	require.NoError(t, waitSocketAccepting(t.Context(), path))
}

func TestFcSysProcAttrChoosesGroupOrSession(t *testing.T) {
	oldSet, oldNoTTY, oldSched := fcSetpgid, noControllingTerminal, sessionSchedules
	t.Cleanup(func() { fcSetpgid, noControllingTerminal, sessionSchedules = oldSet, oldNoTTY, oldSched })
	yes := func() bool { return true }
	no := func() bool { return false }

	fcSetpgid, noControllingTerminal, sessionSchedules = false, yes, no
	require.Equal(t, &syscall.SysProcAttr{Setsid: true}, fcSysProcAttr(), "off: a session of its own as before")

	fcSetpgid, noControllingTerminal, sessionSchedules = true, yes, no
	require.Equal(t, &syscall.SysProcAttr{Setpgid: true}, fcSysProcAttr(), "on, no terminal: only a group of its own")

	fcSetpgid, noControllingTerminal, sessionSchedules = true, no, no
	require.Equal(t, &syscall.SysProcAttr{Setsid: true}, fcSysProcAttr(), "on, from a terminal: still off the terminal")

	fcSetpgid, noControllingTerminal, sessionSchedules = true, yes, yes
	require.Equal(t, &syscall.SysProcAttr{Setsid: true}, fcSysProcAttr(), "on, autogroup schedules by session: keeps one")
}

func TestAutogroupOn(t *testing.T) {
	assert.True(t, autogroupOn("1"))
	assert.False(t, autogroupOn("0"))
	assert.False(t, autogroupOn(""), "no sysctl: no autogroup")
}

func TestRootCPUCgroup(t *testing.T) {
	controllers := map[string]string{
		"/system.slice":           "cpu memory pids",
		"/system.slice/a.service": "cpu memory pids",
		"/user.slice":             "memory pids",
		"/user.slice/b.scope":     "memory pids",
	}
	of := func(p string) string { return controllers[p] }
	for _, tc := range []struct {
		name, procCgroup string
		root             bool
	}{
		{"v1 cpu at the root", "12:cpu,cpuacct:/\n1:name=systemd:/system.slice/nomad.service", true},
		{"v1 cpu below the root (nomad)", "2:cpu,cpuacct:/nomad/x.start\n1:name=systemd:/system.slice/nomad.service", false},
		{"hybrid: v1 cpu wins over the unified line", "0::/user.slice/b.scope\n3:cpu,cpuacct:/nomad/y", false},
		{"v2 at the root", "0::/", true},
		{"v2 with cpu enabled on the path", "0::/system.slice/a.service", false},
		{"v2 without cpu on the path", "0::/user.slice/b.scope", true},
		{"nothing readable", "", true},
	} {
		assert.Equal(t, tc.root, rootCPUCgroup(tc.procCgroup, of), tc.name)
	}
}
