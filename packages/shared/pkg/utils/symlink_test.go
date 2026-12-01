package utils

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSymlinkForce(t *testing.T) {
	t.Parallel()

	link := filepath.Join(t.TempDir(), "rootfs.link")

	require.NoError(t, SymlinkForce("/dev/null", link))
	target, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, "/dev/null", target)

	require.NoError(t, SymlinkForce("/dev/nbd0", link))
	target, err = os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, "/dev/nbd0", target)
}
