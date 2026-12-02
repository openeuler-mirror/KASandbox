//go:build linux

package nbd

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// pair returns the kernel's end of a socket pair as a raw non-blocking fd, and the server end as Open builds it.
func pair(t *testing.T) (int, net.Conn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	require.NoError(t, unix.SetNonblock(fds[0], true))
	server := os.NewFile(uintptr(fds[1]), "server")
	conn, err := net.FileConn(server)
	require.NoError(t, err)
	require.NoError(t, server.Close())
	t.Cleanup(func() { _ = unix.Close(fds[0]); _ = conn.Close() })

	return fds[0], conn
}

// reader stands in for Dispatch.Handle: it blocks in Read until the read fails.
func reader(conn net.Conn) <-chan error {
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		for {
			if _, err := conn.Read(buf); err != nil {
				done <- err

				return
			}
		}
	}()

	return done
}

func waitRead(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the handler's read did not return")

		return nil
	}
}

func requireEOF(t *testing.T, kfd int) {
	t.Helper()
	n, err := unix.Read(kfd, make([]byte, 16))
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestStopServingQuietKeepsTheKernelEndConnected(t *testing.T) {
	kfd, conn := pair(t)
	done := reader(conn)
	kept, errs := stopServing([]io.Closer{conn}, true)
	require.Empty(t, errs)
	require.NotNil(t, kept)
	require.Len(t, kept.conns, 1)
	err := waitRead(t, done)
	require.True(t, errors.Is(err, os.ErrDeadlineExceeded), "read ended with %v", err)
	n, err := unix.SendmsgN(kfd, make([]byte, 28), nil, nil, unix.MSG_NOSIGNAL)
	require.NoError(t, err)
	require.Equal(t, 28, n)
	_, err = unix.Read(kfd, make([]byte, 16))
	require.ErrorIs(t, err, unix.EAGAIN)
	// The unread command resets the connection instead of ending it.
	require.Empty(t, kept.close())
	require.Empty(t, kept.close())
	_, err = unix.Read(kfd, make([]byte, 16))
	require.ErrorIs(t, err, unix.ECONNRESET)
}

func TestStopServingDefaultClosesTheServerEnd(t *testing.T) {
	kfd, conn := pair(t)
	done := reader(conn)
	kept, errs := stopServing([]io.Closer{conn}, false)
	require.Empty(t, errs)
	require.Nil(t, kept)
	err := waitRead(t, done)
	require.True(t, errors.Is(err, net.ErrClosed), "read ended with %v", err)
	requireEOF(t, kfd)
	_, err = unix.SendmsgN(kfd, make([]byte, 28), nil, nil, unix.MSG_NOSIGNAL)
	require.ErrorIs(t, err, unix.EPIPE)
}

type plainCloser struct{ closed bool }

func (p *plainCloser) Close() error { p.closed = true; return nil }

func TestStopServingQuietClosesWhatTakesNoDeadline(t *testing.T) {
	p := &plainCloser{}
	kept, errs := stopServing([]io.Closer{p}, true)
	require.Empty(t, errs)
	require.Nil(t, kept)
	require.True(t, p.closed)
}

func TestKeptEndsGuardClosesAStuckDisconnect(t *testing.T) {
	require.Equal(t, 1, nbdGenlAttrIndex, "NBD_ATTR_INDEX of include/uapi/linux/nbd-netlink.h, sent by the disconnect")
	kfd, conn := pair(t)
	kept, errs := stopServing([]io.Closer{conn}, true)
	require.Empty(t, errs)
	stop := kept.guard(50 * time.Millisecond)
	defer stop()
	require.Eventually(t, func() bool {
		n, err := unix.Read(kfd, make([]byte, 16))

		return err == nil && n == 0
	}, 5*time.Second, 10*time.Millisecond)
	require.Empty(t, kept.close())
}

func TestKeptEndsGuardStoppedInTimeKeepsTheEnd(t *testing.T) {
	kfd, conn := pair(t)
	kept, errs := stopServing([]io.Closer{conn}, true)
	require.Empty(t, errs)
	stop := kept.guard(50 * time.Millisecond)
	stop()
	time.Sleep(150 * time.Millisecond)
	_, err := unix.Read(kfd, make([]byte, 16))
	require.ErrorIs(t, err, unix.EAGAIN)
	require.Empty(t, kept.close())
	requireEOF(t, kfd)
}

func TestNilKeptEnds(t *testing.T) {
	var kept *keptEnds
	kept.guard(time.Millisecond)()
	require.Nil(t, kept.close())
}
