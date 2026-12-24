package vmm

import (
	"os"
	"os/exec"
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

func TestHolderScriptDropsContainerMounts(t *testing.T) {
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
		"35 21 0:44 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/ccc/rootfs rw - overlay overlay rw",
		"36 21 8:16 / /var/lib/kubelet/pods/ddd/volumes/kubernetes.io~csi/pvc-1/mount rw - ext4 /dev/sdb rw",
		"37 21 259:4 / /var/lib/kubelet rw - ext4 /dev/nvme0n1p4 rw",
		"33 21 0:42 / /tmp/templates rw - tmpfs tmpfs rw",
		"34 21 0:43 / /home/data/overlay2/notes rw - ext4 /dev/nvme0n1p3 rw",
	}, "\n") + "\n"
	cmd := exec.Command(awk, prog)
	cmd.Stdin = strings.NewReader(mountinfo)
	out, err := cmd.Output()
	require.NoError(t, err)
	require.Equal(t, []string{
		"/var/lib/docker/overlay2/aaa/merged",
		"/home/docker/overlay2/0b83e99d68d3/merged",
		"/run/containerd/io.containerd.runtime.v2.task/k8s.io/ccc/rootfs",
		"/var/lib/kubelet/pods/ddd/volumes/kubernetes.io~csi/pvc-1/mount",
	}, strings.Fields(string(out)))
}

func TestDirectPrepareReadyChecksFlagsAndState(t *testing.T) { //nolint:paralleltest // mutates package-wide probe state
	origPrepOK := pinnedMountNS.prepareVMOK
	origDirectOK := pinnedMountNS.directOK
	origHolderGone := pinnedMountNS.holderGone.Load()
	t.Cleanup(func() {
		pinnedMountNS.prepareVMOK = origPrepOK
		pinnedMountNS.directOK = origDirectOK
		pinnedMountNS.holderGone.Store(origHolderGone)
	})

	require.False(t, DirectPrepareReady(t.Context(), ""))
	require.False(t, DirectPrepareReady(t.Context(), "disabled"))
	require.False(t, DirectPrepareReady(t.Context(), "ip-netns-exec"))

	pinnedMountNS.prepareVMOK = true
	pinnedMountNS.directOK = false
	pinnedMountNS.holderGone.Store(false)
	require.False(t, DirectPrepareReady(t.Context(), "/nonexistent-helper"))

	pinnedMountNS.directOK = true
	pinnedMountNS.holderGone.Store(true)
	require.False(t, DirectPrepareReady(t.Context(), "/bin/true"))
}

func TestExtendStartCommandClosesFilesOnce(t *testing.T) {
	t.Parallel()
	for _, withTap := range []bool{false, true} {
		netnsFile, err := os.Open(os.DevNull)
		require.NoError(t, err)
		var tapQueue *os.File
		var tapEnv []string
		if withTap {
			tapQueue, err = os.Open(os.DevNull)
			require.NoError(t, err)
			tapEnv = []string{"FC_TAP_FD=4"}
		}
		cmd := exec.Command("true")
		cmd.ExtraFiles = []*os.File{netnsFile}
		closeFn := extendStartCommand(cmd, netnsFile, tapQueue, tapEnv)
		if withTap {
			require.Len(t, cmd.ExtraFiles, 2)
			require.Contains(t, cmd.Env, "FC_TAP_FD=4")
		}
		closeFn()
		require.ErrorIs(t, netnsFile.Close(), os.ErrClosed)
		if withTap {
			require.ErrorIs(t, tapQueue.Close(), os.ErrClosed)
		}
		closeFn()
	}
}

func TestBuildStartCommandFallsBackWhenNotRestored(t *testing.T) {
	t.Parallel()
	tapQueue, err := os.Open(os.DevNull)
	require.NoError(t, err)
	cmd, done := BuildStartCommand(t.Context(), t.Context(), StartCommandOptions{
		MetricPrefix:    "sv",
		Helper:          "/opt/e2b-infra/bin/vmm-netns-exec",
		StartScript:     "echo hi",
		RestoredSandbox: false,
		TapQueue:        tapQueue,
	})
	defer done()
	require.Equal(t, []string{"unshare", "-m", "--", "bash", "-c", "echo hi"}, cmd.Args)
	require.ErrorIs(t, tapQueue.Close(), os.ErrClosed)
}
