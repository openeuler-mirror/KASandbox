//go:build linux

package network

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The fake keeper closes the descriptors it received when the test ends.
//
//nolint:paralleltest // replaces the package's keeper
func TestTapKeeperPass(t *testing.T) {
	received := installFakeKeeper(t, maxPassedFDsForTest, nil)
	var first, second [2]int
	require.NoError(t, unix.Pipe2(first[:], unix.O_CLOEXEC))
	defer unix.Close(first[0])
	defer unix.Close(first[1])
	require.NoError(t, unix.Pipe2(second[:], unix.O_CLOEXEC))
	defer unix.Close(second[0])
	defer unix.Close(second[1])
	require.NoError(t, keeper.Load().pass(first[1], second[1]))
	fds := <-received
	require.Len(t, fds, 2)
	for i, read := range []int{first[0], second[0]} {
		_, err := unix.Write(fds[i], []byte{byte('a' + i)})
		require.NoError(t, err)
		buf := make([]byte, 1)
		n, err := unix.Read(read, buf)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		assert.Equal(t, byte('a'+i), buf[0], "descriptor %d arrived out of order", i)
	}
	installFakeKeeper(t, 0, nil)
	assert.Error(t, keeper.Load().pass(first[1]))
}

func TestCheckTapQueueNetns(t *testing.T) {
	var pipe [2]int
	require.NoError(t, unix.Pipe2(pipe[:], unix.O_CLOEXEC))
	defer unix.Close(pipe[0])
	defer unix.Close(pipe[1])
	require.Error(t, checkTapQueueNetns(pipe[0], "/proc/self/ns/net"))
	if os.Geteuid() != 0 {
		t.Skip("creating a tap needs root")
	}
	// A container without the tun device or CAP_NET_ADMIN, such as the CI gate, cannot create a tap even as root.
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		t.Skipf("cannot open /dev/net/tun: %v", err)
	}
	require.NoError(t, err)
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("e2btapq0")
	require.NoError(t, err)
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_MULTI_QUEUE)
	err = unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr)
	if errors.Is(err, unix.EPERM) {
		t.Skipf("creating a tap needs CAP_NET_ADMIN: %v", err)
	}
	require.NoError(t, err)
	require.NoError(t, checkTapQueueNetns(fd, "/proc/self/ns/net"))
	// SIOCGSKNS alone would pass any socket of this namespace.
	sock, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer unix.Close(sock)
	require.Error(t, checkTapQueueNetns(sock, "/proc/self/ns/net"))
	// Process 1 is in another namespace only under unshare -n.
	var self, init unix.Stat_t
	require.NoError(t, unix.Stat("/proc/self/ns/net", &self))
	require.NoError(t, unix.Stat("/proc/1/ns/net", &init))
	if self.Ino == init.Ino {
		t.Skip("run under unshare -n to check another namespace")
	}
	require.Error(t, checkTapQueueNetns(fd, "/proc/1/ns/net"))
}
