//go:build linux

package fc

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/cgroup"
	sbxlogger "github.com/e2b-dev/infra/packages/shared/pkg/logger/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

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
