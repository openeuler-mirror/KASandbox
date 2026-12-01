package fc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

// The slim holder drops the container overlays wherever the docker data root
// is, and keeps the mounts Firecracker needs.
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

// A Firecracker that is never started still gives back the netns fd and the
// TAP queue: ReleaseStartFiles closes the parent's copies, once, and does
// nothing after the start already closed them.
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

// writeHelper puts a fake netns exec helper at path, by a rename as a package
// upgrade does, with an mtime of its own.
func writeHelper(t *testing.T, path, script string, mtime time.Time) {
	t.Helper()

	tmp := path + ".new"
	require.NoError(t, os.WriteFile(tmp, []byte("#!/bin/sh\n"+script), 0o755))
	require.NoError(t, os.Chtimes(tmp, mtime, mtime))
	require.NoError(t, os.Rename(tmp, path))
}

// A helper binary replaced in place while the orchestrator runs is probed
// again before a start passes it -mntns: an older one exits on the unknown
// option (a rollback), and a newer one gets the direct chain back.
//
//nolint:paralleltest // replaces the package's helper probe state
func TestStartHelperCapsProbesAReplacedHelper(t *testing.T) {
	t.Setenv(directHelperEnv, "1")
	t.Setenv(prepareVMEnv, "")
	saved := helperProbes.caps.Load()
	t.Cleanup(func() { helperProbes.caps.Store(saved) })

	const knowsMntns = `case "$*" in *--probe*) exit 0;; esac; exit 1`
	const oldHelper = `case "$*" in *-mntns*) echo "flag provided but not defined: -mntns" >&2; exit 2;; *--probe*) exit 0;; esac; exit 1`
	helper := filepath.Join(t.TempDir(), "fc-netns-exec")
	now := time.Now()
	writeHelper(t, helper, knowsMntns, now)

	key, ok := helperBinaryKey(helper)
	require.True(t, ok)
	helperProbes.caps.Store(&helperCaps{key: key, prepareVM: true, direct: true})
	prep, direct := startHelperCaps(helper, "/proc/self/ns/mnt")
	require.True(t, prep)
	require.True(t, direct, "the probed binary: no probe again")

	writeHelper(t, helper, oldHelper, now.Add(time.Second))
	prep, direct = startHelperCaps(helper, "/proc/self/ns/mnt")
	require.True(t, prep)
	require.False(t, direct, "the older helper must not get -mntns")

	writeHelper(t, helper, knowsMntns, now.Add(2*time.Second))
	prep, direct = startHelperCaps(helper, "/proc/self/ns/mnt")
	require.True(t, prep)
	require.True(t, direct, "the newer helper gets the direct chain back")
}
