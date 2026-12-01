package fc

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// boundSocket binds a Unix socket at path without listening, which is the state
// Firecracker's API socket is in between bind and listen.
func boundSocket(t *testing.T, path string) int {
	t.Helper()

	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Close(fd) })
	require.NoError(t, syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}))

	return fd
}

func TestWaitSocketAccepting(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "fc.sock")
	fd := boundSocket(t, path)

	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = syscall.Listen(fd, 1)
	}()

	require.NoError(t, waitSocketAccepting(t.Context(), path))
}

func TestWaitSocketAcceptingGivesUp(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "fc.sock")
	boundSocket(t, path)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	require.Error(t, waitSocketAccepting(ctx, path))
}
