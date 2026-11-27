//go:build linux

package fc

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/cgroup"
	sbxlogger "github.com/e2b-dev/infra/packages/shared/pkg/logger/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func TestExitedByItself(t *testing.T) {
	t.Parallel()

	exited := func(code int) syscall.WaitStatus { return syscall.WaitStatus(code << 8) }
	signaled := func(sig syscall.Signal, core bool) syscall.WaitStatus {
		status := syscall.WaitStatus(sig)
		if core {
			status |= 0x80
		}

		return status
	}

	tests := []struct {
		name          string
		status        syscall.WaitStatus
		threadFailure bool
		want          bool
	}{
		{"exit 0", exited(0), false, false},
		{"failed restore exit 1", exited(1), false, false},
		{"exit status on our SIGTERM", exited(3), false, false},
		{"vCPU spawn failure exit 1", exited(1), true, true},
		{"helper thread failure exit 2", exited(2), true, true},
		{"firecracker panic", signaled(syscall.SIGABRT, true), false, true},
		{"API thread panic", signaled(syscall.SIGABRT, true), true, true},
		{"segfault", signaled(syscall.SIGSEGV, false), false, true},
		{"SIGTERM", signaled(syscall.SIGTERM, false), false, false},
		{"SIGTERM after a thread failure", signaled(syscall.SIGTERM, false), true, false},
		{"SIGKILL", signaled(syscall.SIGKILL, false), false, false},
		{"SIGKILL after a thread failure", signaled(syscall.SIGKILL, false), true, false},
		{"stopped", syscall.WaitStatus(0x7f | syscall.SIGSTOP<<8), true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, exitedByItself(tt.status, tt.threadFailure))
		})
	}
}

// vcpuSpawnErr is the error of a snapshot load whose vCPU thread could not be
// spawned, as Firecracker 1.14 returns it.
func vcpuSpawnErr(errno string) error {
	return fmt.Errorf("error loading snapshot: %w", errors.New(`[PUT /snapshot/load][400] loadSnapshotBadRequest {"fault_message":"Load snapshot error: `+
		`Failed to restore from snapshot: Failed to build microVM from snapshot: Failed to start vCPUs: Vcpu handle error: Failed to spawn vCPU thread: `+errno+`"}`))
}

func TestThreadCreateFailed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
		want bool
	}{
		{"vCPU spawn EAGAIN", vcpuSpawnErr("Resource temporarily unavailable (os error 11)").Error(), true},
		{"vCPU spawn ENOMEM", vcpuSpawnErr("Cannot allocate memory (os error 12)").Error(), true},
		{"API thread panic", "Running Firecracker v1.14.4\n" +
			"Firecracker panicked at src/firecracker/src/api_server_adapter.rs:200:10:\n" +
			`API thread spawn failed.: Os { code: 11, kind: WouldBlock, message: "Resource temporarily unavailable" }` + "\n", true},
		{"Go runtime", "runtime: failed to create new OS thread (have 7 already; errno=11)\n" +
			"runtime: may need to increase max user processes (ulimit -u)\nfatal error: newosproc\n", true},
		{"empty", "", false},
		{"invalid snapshot", `[PUT /snapshot/load][400] loadSnapshotBadRequest {"fault_message":"Load snapshot error: Invalid snapshot version"}`, false},
		{"out of memory without spawn", `[PUT /snapshot/load][400] loadSnapshotBadRequest {"fault_message":"Load snapshot error: ` +
			`Failed to restore from snapshot: Cannot allocate memory (os error 12)"}`, false},
		{"spawn and errno on different lines", "Failed to spawn vCPU thread\nResource temporarily unavailable (os error 11)\n", false},
		{"connection reset", "error setting fc metrics: read: connection reset by peer", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, threadCreateFailed(tt.text))
		})
	}
}

func newStartTestProcess(t *testing.T, script string) *Process {
	t.Helper()

	dir := t.TempDir()

	return &Process{
		cmd:                   exec.Command("sh", "-c", script),
		closeNetnsFD:          func() {},
		firecrackerSocketPath: filepath.Join(dir, "fc.sock"),
		metricsPath:           filepath.Join(dir, "metrics.fifo"),
		files:                 &storage.SandboxFiles{SandboxID: "test"},
		Exit:                  utils.NewErrorOnce(),
	}
}

// configureWithin runs configure and fails the test if it does not return in time.
func configureWithin(t *testing.T, ctx context.Context, p *Process) error {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		done <- p.configure(ctx, sbxlogger.SandboxMetadata{}, nil, nil, cgroup.NoCgroupFD)
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("configure did not return")

		return nil
	}
}

// A Firecracker that panics before its API socket accepts dies on a signal
// (SIGABRT; SIGUSR1 here, which dumps no core) that a stop never sends.
func TestConfigureReportsProcessKilledByOwnSignal(t *testing.T) {
	t.Parallel()

	p := newStartTestProcess(t, `echo "API thread spawn failed." >&2; kill -USR1 $$`)

	err := configureWithin(t, t.Context(), p)
	require.Error(t, err)

	var startExit *StartExitError
	require.ErrorAs(t, err, &startExit)
	assert.Contains(t, startExit.Reason(), "user defined signal 1")
	assert.Contains(t, startExit.Output, "API thread spawn failed.")
	assert.Contains(t, err.Error(), "error waiting for fc process")
	assert.Same(t, startExit, p.startExit.Load())
	require.Error(t, p.Exit.Wait())
}

// The launch helper that dies before its exec, as fc-netns-exec does when the
// Go runtime cannot create a thread, exits with a status.
func TestConfigureReportsHelperExitStatus(t *testing.T) {
	t.Parallel()

	p := newStartTestProcess(t, `echo "runtime: failed to create new OS thread (have 2 already; errno=12)" >&2; exit 2`)

	err := configureWithin(t, t.Context(), p)

	var startExit *StartExitError
	require.ErrorAs(t, err, &startExit)
	assert.Equal(t, "exit status 2", startExit.Reason())
	assert.Contains(t, startExit.Output, "failed to create new OS thread")
}

// Firecracker exits with a status on a failed restore, which most of the time
// fails the same way again; without a thread failure that is not reported.
func TestConfigureDoesNotReportExitStatus(t *testing.T) {
	t.Parallel()

	for _, code := range []string{"0", "1"} {
		t.Run("exit "+code, func(t *testing.T) {
			t.Parallel()

			p := newStartTestProcess(t, `echo "Invalid snapshot version" >&2; exit `+code)

			err := configureWithin(t, t.Context(), p)
			require.Error(t, err)

			var startExit *StartExitError
			require.NotErrorAs(t, err, &startExit)
			assert.Nil(t, p.startExit.Load())
		})
	}
}

func TestConfigureDoesNotReportKilledProcess(t *testing.T) {
	t.Parallel()

	for _, sig := range []string{"KILL", "TERM"} {
		t.Run(sig, func(t *testing.T) {
			t.Parallel()

			p := newStartTestProcess(t, "kill -"+sig+" $$")

			err := configureWithin(t, t.Context(), p)
			require.Error(t, err)

			var startExit *StartExitError
			require.NotErrorAs(t, err, &startExit)
			assert.Nil(t, p.startExit.Load())
		})
	}
}

// Our cancellation ends the socket wait and stops the process; a process that
// answers SIGTERM with an exit status has not exited by itself.
func TestConfigureDoesNotReportOurCancellation(t *testing.T) {
	t.Parallel()

	p := newStartTestProcess(t, `trap 'exit 3' TERM; while :; do sleep 0.01; done`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)

	err := configureWithin(t, ctx, p)
	require.Error(t, err)

	var startExit *StartExitError
	require.NotErrorAs(t, err, &startExit)
	assert.Nil(t, p.startExit.Load())
	require.ErrorContains(t, p.Exit.Wait(), "exit status 3")
}

func TestFinishStart(t *testing.T) {
	t.Parallel()

	apiErr := errors.New("error setting fc metrics: read: connection reset by peer")
	startExit := &StartExitError{Output: "panicked", err: errors.New("error waiting for fc process: signal: aborted (core dumped)")}

	t.Run("attaches the exit to a failed API call", func(t *testing.T) {
		t.Parallel()

		p := &Process{}
		p.startExit.Store(startExit)

		err := p.finishStart(apiErr, false)

		var got *StartExitError
		require.ErrorAs(t, err, &got)
		assert.Same(t, startExit, got)
		require.ErrorIs(t, err, apiErr)
		assert.False(t, p.startDone.Load())
	})

	t.Run("keeps an error that carries the exit", func(t *testing.T) {
		t.Parallel()

		p := &Process{}
		p.startExit.Store(startExit)

		err := errors.Join(errors.New("error waiting for fc socket"), startExit)
		assert.Same(t, err, p.finishStart(err, false))
	})

	t.Run("no exit recorded", func(t *testing.T) {
		t.Parallel()

		p := &Process{}
		assert.Same(t, apiErr, p.finishStart(apiErr, false))
	})

	t.Run("deterministic API error", func(t *testing.T) {
		t.Parallel()

		loadErr := errors.New(`error loading snapshot: [PUT /snapshot/load][400] loadSnapshotBadRequest {"fault_message":"Load snapshot error: Invalid snapshot version"}`)

		p := &Process{}
		assert.Same(t, loadErr, p.finishStart(loadErr, false))
	})

	t.Run("wraps an API error reporting a thread failure", func(t *testing.T) {
		t.Parallel()

		loadErr := vcpuSpawnErr("Resource temporarily unavailable (os error 11)")

		p := &Process{cmd: &exec.Cmd{}, Exit: utils.NewErrorOnce()}
		err := p.finishStart(loadErr, false)

		var got *StartExitError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, loadErr.Error(), err.Error())
		require.ErrorIs(t, err, loadErr)
		assert.Equal(t, "unknown", got.Reason())
		assert.False(t, p.startDone.Load())
	})

	t.Run("wraps a failure the output reports as a thread failure", func(t *testing.T) {
		t.Parallel()

		cmd := exec.Command("true")
		require.NoError(t, cmd.Run())

		p := &Process{cmd: cmd, Exit: utils.NewErrorOnce()}
		_, _ = p.startOutput.Write([]byte("runtime: failed to create new OS thread (have 2 already; errno=11)\n"))
		p.Exit.SetError(nil)

		err := p.finishStart(apiErr, false)

		var got *StartExitError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, apiErr.Error(), err.Error())
		require.ErrorIs(t, err, apiErr)
		assert.Same(t, cmd.ProcessState, got.State)
		assert.Equal(t, "exit status 0", got.Reason())
		assert.Contains(t, got.Output, "failed to create new OS thread")
	})

	t.Run("failure after the VM runs", func(t *testing.T) {
		t.Parallel()

		p := &Process{}
		p.startExit.Store(startExit)

		err := p.finishStart(apiErr, true)
		assert.Same(t, apiErr, err)
		assert.True(t, p.startDone.Load())
	})

	t.Run("success ends the start", func(t *testing.T) {
		t.Parallel()

		p := &Process{}
		_, _ = p.startOutput.Write([]byte("Running Firecracker"))

		require.NoError(t, p.finishStart(nil, false))
		assert.True(t, p.startDone.Load())
		assert.Empty(t, p.startOutput.String())

		_, _ = p.startOutput.Write([]byte("later log line"))
		assert.Empty(t, p.startOutput.String())

		cause := errors.New("fc process exited")
		assert.Same(t, cause, p.recordStartExit(nil, cause))
		assert.Nil(t, p.startExit.Load())
	})
}

func TestOutputTailKeepsLastBytes(t *testing.T) {
	t.Parallel()

	var tail outputTail

	line := strings.Repeat("x", 1000) + "\n"
	for range 10 {
		_, err := tail.Write([]byte(line))
		require.NoError(t, err)
	}
	_, _ = tail.Write([]byte("fatal error: newosproc\n"))

	got := tail.String()
	assert.Len(t, got, startOutputMax)
	assert.True(t, strings.HasSuffix(got, "fatal error: newosproc\n"))

	big := strings.Repeat("y", 2*startOutputMax) + "end"
	n, err := tail.Write([]byte(big))
	require.NoError(t, err)
	assert.Equal(t, len(big), n)
	assert.Equal(t, big[len(big)-startOutputMax:], tail.String())
}
