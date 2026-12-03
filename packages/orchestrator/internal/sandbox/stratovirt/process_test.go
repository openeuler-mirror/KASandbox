package stratovirt

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sbxlogger "github.com/e2b-dev/infra/packages/shared/pkg/logger/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// The start watchdog of a sandbox asks for the pid from another goroutine while the process is being started.
func TestPidWhileStarting(t *testing.T) {
	p := &Process{
		qmpSocket: filepath.Join(t.TempDir(), "qmp.sock"),
		qmpClient: newQMPClient(""),
		exitOnce:  utils.NewErrorOnce(),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	polled := make(chan struct{})
	go func() {
		defer close(polled)
		for ctx.Err() == nil {
			_, _ = p.Pid()
		}
	}()

	cmd := exec.Command("sleep", "60")
	err := p.startProcess(ctx, sbxlogger.SandboxMetadata{}, nil, nil, cmd, nil)
	<-polled
	require.Error(t, err, "the QMP socket never appears")
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.exitOnce.Done()
	})

	pid, err := p.Pid()
	require.NoError(t, err)
	assert.Equal(t, cmd.Process.Pid, pid)
}
