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

// TestConfigureReturnsWhenFirecrackerIsKilled covers a Firecracker killed
// before it created its socket, after the caller's deadline had passed: the
// socket wait ignores that deadline and used to run to its own bound of 300 s.
func TestConfigureReturnsWhenFirecrackerIsKilled(t *testing.T) {
	dir := t.TempDir()
	p := &Process{
		cmd:                   exec.Command("sh", "-c", "sleep 0.2; kill -KILL $$"),
		closeNetnsFD:          func() {},
		firecrackerSocketPath: filepath.Join(dir, "fc.sock"),
		metricsPath:           filepath.Join(dir, "metrics.fifo"),
		files:                 &storage.SandboxFiles{SandboxID: "test"},
		exit:                  utils.NewErrorOnce(),
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- p.configure(ctx, sbxlogger.SandboxMetadata{}, nil, nil, cgroup.NoCgroupFD)
	}()

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("configure kept waiting for the socket of a killed firecracker")
	}
}
