package fc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
)

// Once the holder has exited and been reaped, holderGone is set, so starts
// stop using /proc/<pid>/ns/mnt: the pid may already belong to another
// process.
func TestWatchHolderMarksHolderGone(t *testing.T) { //nolint:paralleltest // pinnedMountNS is process-wide
	pinnedMountNS.holderGone.Store(false)
	t.Cleanup(func() { pinnedMountNS.holderGone.Store(false) })

	cmd := exec.Command("true")
	require.NoError(t, cmd.Start())
	watchHolder(cmd)

	require.Eventually(t, pinnedMountNS.holderGone.Load, 5*time.Second, 10*time.Millisecond)
}

func TestHolderScriptDropsDockerOverlays(t *testing.T) {
	t.Parallel()
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk not found")
	}
	start := strings.Index(holderScript, "awk '")
	require.GreaterOrEqual(t, start, 0)
	prog := holderScript[start+len("awk '"):]
	prog = prog[:strings.Index(prog, "'")]
	// /proc/self/mountinfo lines: the fifth field is the mount point
	mountinfo := strings.Join([]string{
		"21 1 259:2 / / rw,relatime - ext4 /dev/root rw",
		"30 21 0:40 / /var/lib/docker/overlay2/aaa/merged rw - overlay overlay rw",
		"31 21 0:41 / /home/docker/overlay2/0b83e99d68d3/merged rw - overlay overlay rw",
		"32 21 259:3 / /orchestrator rw,relatime - ext4 /dev/nvme0n1p2 rw",
		"33 21 0:42 / /tmp/templates rw - tmpfs tmpfs rw",
		"34 21 0:43 / /home/data/overlay2/notes rw - ext4 /dev/nvme0n1p3 rw",
	}, "\n") + "\n"
	cmd := exec.Command(awk, prog)
	cmd.Stdin = strings.NewReader(mountinfo)
	out, err := cmd.Output()
	require.NoError(t, err)
	require.Equal(t, "/var/lib/docker/overlay2/aaa/merged\n/home/docker/overlay2/0b83e99d68d3/merged\n", string(out))
}

func TestReleaseStartFilesClosesTheStartChainFiles(t *testing.T) {
	t.Parallel()
	for _, withTap := range []bool{false, true} {
		netnsFile, err := os.Open(os.DevNull)
		require.NoError(t, err)
		var tapQueue *os.File
		if withTap {
			tapQueue, err = os.Open(os.DevNull)
			require.NoError(t, err)
		}
		cmd := exec.Command("true")
		cmd.ExtraFiles = []*os.File{netnsFile}
		p := &Process{closeNetnsFD: extendStartCommand(cmd, netnsFile, tapQueue)}
		p.ReleaseStartFiles()
		require.ErrorIs(t, netnsFile.Close(), os.ErrClosed)
		if withTap {
			require.ErrorIs(t, tapQueue.Close(), os.ErrClosed)
		}
		// Called again from the cleanup after configure closed them.
		p.ReleaseStartFiles()
		p.closeNetnsFD()
	}
	// The fallback start chain has nothing to close.
	(&Process{closeNetnsFD: func() {}}).ReleaseStartFiles()
	(&Process{}).ReleaseStartFiles()
}

func TestBuildStartCommandFallsBackWhenTheHelperDoesNotRun(t *testing.T) {
	t.Parallel()
	config, err := cfg.ParseBuilder()
	require.NoError(t, err)
	// Runs but is not the helper, so the script uses ip netns exec, which needs the host mount table.
	helper := filepath.Join(t.TempDir(), "fc-netns-exec")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	config.FirecrackerNetnsExecHelper = helper
	cmd, done := buildStartCommand(t.Context(), t.Context(), config, "true", nil, true, []string{helper, "--prepare-vm"}, "/fc/firecracker")
	defer done()
	require.Equal(t, []string{"unshare", "-m", "--", "bash", "-c", "true"}, cmd.Args)
}
