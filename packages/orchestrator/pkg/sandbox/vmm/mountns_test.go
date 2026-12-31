package vmm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// The namespace is made by a child that is gone afterwards; it has to stay usable through the open file alone.
func TestPinnedMountNSOutlivesItsChild(t *testing.T) {
	t.Parallel()
	// root in a container may still not be allowed to
	if err := exec.Command("unshare", "-m", "true").Run(); err != nil {
		t.Skip("cannot make a mount namespace: ", err)
	}
	ns, err := newPinnedMountNS(t.Context())
	require.NoError(t, err)
	defer ns.Close()
	path := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), ns.Fd())
	inside, err := exec.Command("nsenter", "--mount="+path, "readlink", "/proc/self/ns/mnt").Output()
	require.NoError(t, err)
	host, err := os.Readlink("/proc/self/ns/mnt")
	require.NoError(t, err)
	require.NotEqual(t, host, strings.TrimSpace(string(inside)))
}

func TestPinScriptDropsContainerMounts(t *testing.T) {
	t.Parallel()
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk not found")
	}
	start := strings.Index(pinScript, "awk '")
	require.GreaterOrEqual(t, start, 0)
	prog := pinScript[start+len("awk '"):]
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
	t.Cleanup(func() {
		pinnedMountNS.prepareVMOK = origPrepOK
		pinnedMountNS.directOK = origDirectOK
	})

	require.False(t, DirectPrepareReady(t.Context(), ""))
	require.False(t, DirectPrepareReady(t.Context(), "disabled"))
	require.False(t, DirectPrepareReady(t.Context(), "ip-netns-exec"))

	pinnedMountNS.prepareVMOK = true
	pinnedMountNS.directOK = false
	require.False(t, DirectPrepareReady(t.Context(), "/nonexistent-helper"))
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

//nolint:paralleltest // sets PATH, replaces the package's pinned mount namespace
func TestPinnedMountNSOutlivesTheStartThatMakesIt(t *testing.T) {
	bin := t.TempDir()
	for name, script := range map[string]string{
		"unshare": "echo; read _", // like the pin script: its namespace is there, wait until it is open
		"nsenter": "exit 0",
		"helper":  "exit 0",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755))
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	pinnedMountNS.once = sync.Once{}
	t.Cleanup(func() {
		if pinnedMountNS.ns != nil {
			pinnedMountNS.ns.Close()
		}
		pinnedMountNS.once, pinnedMountNS.path, pinnedMountNS.err, pinnedMountNS.ns = sync.Once{}, "", nil, nil
		pinnedMountNS.prepareVMOK, pinnedMountNS.directOK = false, false
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	path, err := pinnedMountNSPath(ctx, filepath.Join(bin, "helper"))
	require.NoError(t, err, "the canceled start left the node without the pinned mount namespace")
	require.NotEmpty(t, path)
}
