//go:build linux

package fc

import (
	"bytes"
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A spawner killed with SIGKILL, as the OOM killer would: the starts that come
// to it start from the orchestrator until the backoff has passed, then a new
// spawner process takes them again.
//
//nolint:paralleltest // replaces the package's spawners
func TestSpawnerKilledIsStartedAgain(t *testing.T) {
	spawner.mu.Lock()
	savedSlots := spawner.slots
	spawner.slots = nil
	spawner.mu.Unlock()
	savedN, savedBase := fcSpawners, spawnerRestartBase
	fcSpawners, spawnerRestartBase = 1, 200*time.Millisecond
	t.Cleanup(func() {
		spawner.mu.Lock()
		for _, sl := range spawner.slots {
			if sl.client != nil {
				sl.client.kill("test ends")
			}
		}
		spawner.slots = savedSlots
		spawner.mu.Unlock()
		fcSpawners, spawnerRestartBase = savedN, savedBase
	})

	start := func() (*Process, string) {
		var out bytes.Buffer
		cmd := exec.Command("sh", "-c", "echo started")
		cmd.Stdout = &out
		p := &Process{cmd: cmd, processExt: processExt{execCtx: context.Background()}}
		require.NoError(t, p.startCmd(context.Background()))
		_ = p.waitCmd()

		return p, out.String()
	}

	first, err := getSpawner()
	require.NoError(t, err)
	require.NotNil(t, first.proc)
	p, out := start()
	require.NotNil(t, p.spawned, "started through the spawner")
	require.Equal(t, "started\n", out)

	require.NoError(t, first.proc.Kill())
	require.Eventually(t, func() bool { dead, _ := first.deadState(); return dead }, 10*time.Second, 10*time.Millisecond)

	p, out = start()
	require.Nil(t, p.spawned, "within the backoff the start does not wait for a spawner")
	require.Equal(t, "started\n", out)

	var second *spawnerClient
	require.Eventually(t, func() bool {
		second, err = getSpawner()

		return err == nil
	}, 10*time.Second, 50*time.Millisecond)
	require.NotSame(t, first, second)
	require.NotEqual(t, first.proc.Pid, second.proc.Pid)
	p, out = start()
	require.NotNil(t, p.spawned, "a new spawner takes the starts again")
	require.Equal(t, "started\n", out)
	require.Equal(t, int64(1), liveSpawners())
}
