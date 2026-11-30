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

func TestTapKeeperPass(t *testing.T) {
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	k := &tapKeeper{conn: os.NewFile(uintptr(sp[0]), "tap-keeper")}
	defer k.conn.Close()
	defer unix.Close(sp[1])

	var pipe [2]int
	require.NoError(t, unix.Pipe2(pipe[:], unix.O_CLOEXEC))
	defer unix.Close(pipe[0])
	defer unix.Close(pipe[1])

	got := make(chan []int, 1)
	go func() {
		buf := make([]byte, 16)
		oob := make([]byte, unix.CmsgSpace(4))
		n, oobn, _, _, err := unix.Recvmsg(sp[1], buf, oob, unix.MSG_CMSG_CLOEXEC)
		var fds []int
		if err == nil && string(buf[:n]) == "R" {
			if msgs, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil && len(msgs) == 1 {
				fds, _ = unix.ParseUnixRights(&msgs[0])
			}
		}
		got <- fds
		_, _ = unix.Write(sp[1], []byte("OK"))
	}()

	require.NoError(t, k.pass(pipe[1]))

	fds := <-got
	require.Len(t, fds, 1)
	defer unix.Close(fds[0])

	_, err = unix.Write(fds[0], []byte("x"))
	require.NoError(t, err)
	buf := make([]byte, 1)
	n, err := unix.Read(pipe[0], buf)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// Several descriptors go in one message, in the order given, which the keeper
// closes them in.
func TestTapKeeperPassSeveral(t *testing.T) {
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	k := &tapKeeper{conn: os.NewFile(uintptr(sp[0]), "tap-keeper")}
	defer k.conn.Close()
	defer unix.Close(sp[1])

	var first, second [2]int
	require.NoError(t, unix.Pipe2(first[:], unix.O_CLOEXEC))
	defer unix.Close(first[0])
	defer unix.Close(first[1])
	require.NoError(t, unix.Pipe2(second[:], unix.O_CLOEXEC))
	defer unix.Close(second[0])
	defer unix.Close(second[1])

	got := make(chan []int, 1)
	go func() {
		buf := make([]byte, 16)
		oob := make([]byte, unix.CmsgSpace(4*8))
		n, oobn, _, _, err := unix.Recvmsg(sp[1], buf, oob, unix.MSG_CMSG_CLOEXEC)
		var fds []int
		if err == nil && string(buf[:n]) == "R" {
			if msgs, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil && len(msgs) == 1 {
				fds, _ = unix.ParseUnixRights(&msgs[0])
			}
		}
		got <- fds
		_, _ = unix.Write(sp[1], []byte("OK"))
	}()

	require.NoError(t, k.pass(first[1], second[1]))

	fds := <-got
	require.Len(t, fds, 2)
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])

	for i, read := range []int{first[0], second[0]} {
		_, err = unix.Write(fds[i], []byte{byte('a' + i)})
		require.NoError(t, err)
		buf := make([]byte, 1)
		n, err := unix.Read(read, buf)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		assert.Equal(t, byte('a'+i), buf[0], "descriptor %d arrived out of order", i)
	}
}

func TestTapKeeperPassError(t *testing.T) {
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	k := &tapKeeper{conn: os.NewFile(uintptr(sp[0]), "tap-keeper")}
	defer k.conn.Close()
	defer unix.Close(sp[1])

	go func() {
		buf := make([]byte, 16)
		oob := make([]byte, unix.CmsgSpace(4))
		_, oobn, _, _, _ := unix.Recvmsg(sp[1], buf, oob, 0)
		if msgs, err := unix.ParseSocketControlMessage(oob[:oobn]); err == nil {
			for i := range msgs {
				if fds, err := unix.ParseUnixRights(&msgs[i]); err == nil {
					for _, fd := range fds {
						unix.Close(fd)
					}
				}
			}
		}
		_, _ = unix.Write(sp[1], []byte("ERR no descriptor passed"))
	}()

	assert.Error(t, k.pass(0))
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
	// A container without the tun device or CAP_NET_ADMIN, such as the CI
	// gate, cannot create a tap even as root.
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
