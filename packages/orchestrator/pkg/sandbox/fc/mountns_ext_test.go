package fc

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
