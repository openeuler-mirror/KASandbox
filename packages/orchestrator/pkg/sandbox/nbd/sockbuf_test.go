//go:build linux

package nbd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func withSockSndbuf(t *testing.T, n int) {
	t.Helper()

	old := nbdSockSndbuf
	nbdSockSndbuf = n
	t.Cleanup(func() { nbdSockSndbuf = old })
}

func socketPair(t *testing.T) [2]int {
	t.Helper()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		unix.Close(fds[0])
		unix.Close(fds[1])
	})

	return fds
}

func sndbuf(t *testing.T, fd int) int {
	t.Helper()

	n, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF)
	require.NoError(t, err)

	return n
}

func TestTuneKernelSocketOffKeepsDefault(t *testing.T) {
	withSockSndbuf(t, 0)

	fds := socketPair(t)
	before := sndbuf(t, fds[0])
	tuneKernelSocket(fds[0])
	assert.Equal(t, before, sndbuf(t, fds[0]))
}

func TestTuneKernelSocketSetsBuffer(t *testing.T) {
	// Below the usual wmem_max, so the plain SO_SNDBUF fallback reaches it
	// too when the test does not run as root.
	const want = 48 << 10
	withSockSndbuf(t, want)

	fds := socketPair(t)
	tuneKernelSocket(fds[0])
	// The kernel doubles the value to account for its own overhead.
	assert.Equal(t, 2*want, sndbuf(t, fds[0]))
	// Only the end handed to the kernel changes.
	assert.NotEqual(t, 2*want, sndbuf(t, fds[1]))
}
