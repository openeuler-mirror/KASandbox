package stratovirt

import (
	"encoding/json"
	"net"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

func TestStopNoWaitNotStarted(t *testing.T) {
	t.Parallel()

	p := &Process{
		exitOnce: utils.NewErrorOnce(),
		files:    (&storage.CachePaths{}).NewSandboxFilesWithStaticID("test", "build"),
	}

	waitExit, err := p.StopNoWait(t.Context())
	require.ErrorContains(t, err, "vmm process not started")
	require.Nil(t, waitExit)
	select {
	case <-p.exitOnce.Done():
	default:
		t.Fatal("exitOnce must be resolved when StopNoWait is called on an unstarted process")
	}
}

func TestStopWaitsForExit(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())

	exitOnce := utils.NewErrorOnce()
	go func() {
		_ = cmd.Wait()
		exitOnce.SetError(nil)
	}()

	p := &Process{
		cmd:       cmd,
		exitOnce:  exitOnce,
		qmpClient: newQMPClient("/nonexistent-qmp.sock"),
		files:     (&storage.CachePaths{}).NewSandboxFilesWithStaticID("test", "build"),
	}

	require.NoError(t, p.Stop(t.Context()))
	select {
	case <-p.exitOnce.Done():
	default:
		t.Fatal("Stop returned before process exited")
	}
}

func TestStopNoWaitWaitsForExit(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())

	exitOnce := utils.NewErrorOnce()
	go func() {
		_ = cmd.Wait()
		exitOnce.SetError(nil)
	}()

	p := &Process{
		cmd:       cmd,
		exitOnce:  exitOnce,
		qmpClient: newQMPClient("/nonexistent-qmp.sock"),
		files:     (&storage.CachePaths{}).NewSandboxFilesWithStaticID("test", "build"),
	}

	waitExit, err := p.StopNoWait(t.Context())
	require.NoError(t, err)
	require.NotNil(t, waitExit)
	require.NoError(t, waitExit())

	select {
	case <-p.exitOnce.Done():
	default:
		t.Fatal("waitExit returned before process exited")
	}
}

func TestStopNoWaitDoesNotBlockOnHungQMP(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())

	exitOnce := utils.NewErrorOnce()
	go func() {
		_ = cmd.Wait()
		exitOnce.SetError(nil)
	}()

	// Simulate an open QMP connection whose peer never responds.
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	qmp := &qmpClient{
		conn:    clientConn,
		decoder: json.NewDecoder(clientConn),
	}

	p := &Process{
		cmd:       cmd,
		exitOnce:  exitOnce,
		qmpClient: qmp,
		files:     (&storage.CachePaths{}).NewSandboxFilesWithStaticID("test", "build"),
	}

	start := time.Now()
	waitExit, err := p.StopNoWait(t.Context())
	require.NoError(t, err)
	require.Less(t, time.Since(start), 200*time.Millisecond, "StopNoWait must not block on QMP")
	require.NotNil(t, waitExit)
	require.NoError(t, waitExit())
}
