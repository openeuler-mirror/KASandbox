package util

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/containernetworking/cni/pkg/types"
)

const cniPluginWaitDelay = time.Second

// cniPluginExec runs CNI plugins in their own process group so context cancellation kills child processes too,
// preventing grandchild processes holding stdout/stderr pipes from blocking cmd.Run past the deadline.
type cniPluginExec struct {
	*invoke.DefaultExec
}

var _ invoke.Exec = (*cniPluginExec)(nil)

func newCNIPluginExec() invoke.Exec {
	return &cniPluginExec{
		DefaultExec: &invoke.DefaultExec{
			RawExec: &invoke.RawExec{Stderr: os.Stderr},
		},
	}
}

func (e *cniPluginExec) ExecPlugin(ctx context.Context, pluginPath string, stdinData []byte, environ []string) ([]byte, error) {
	var stdout, stderr bytes.Buffer

	// Retry on "text file busy" matching upstream invoke.RawExec.
	for i := 0; i <= 5; i++ {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, pluginPath)
		cmd.Env = environ
		cmd.Stdin = bytes.NewReader(stdinData)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return err
			}
			return nil
		}
		cmd.WaitDelay = cniPluginWaitDelay

		err := cmd.Run()
		if err == nil {
			break
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(err, ctxErr) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", ctxErr, err)
		}
		if strings.Contains(err.Error(), "text file busy") && i < 5 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
				continue
			}
		}
		return nil, pluginExecErr(err, stdout.Bytes(), stderr.Bytes())
	}

	if e.Stderr != nil && stderr.Len() > 0 {
		_, _ = stderr.WriteTo(e.Stderr)
	}
	return stdout.Bytes(), nil
}

// pluginExecErr mirrors upstream invoke.RawExec.pluginErr so non-timeout plugin errors preserve *types.Error format.
func pluginExecErr(err error, stdout, stderr []byte) error {
	emsg := types.Error{}
	if len(stdout) == 0 {
		if len(stderr) == 0 {
			emsg.Msg = fmt.Sprintf("netplugin failed with no error message: %v", err)
		} else {
			emsg.Msg = fmt.Sprintf("netplugin failed: %q", string(stderr))
		}
	} else if perr := json.Unmarshal(stdout, &emsg); perr != nil {
		emsg.Msg = fmt.Sprintf("netplugin failed but error parsing its diagnostic message %q: %v", string(stdout), perr)
	}
	return &emsg
}
