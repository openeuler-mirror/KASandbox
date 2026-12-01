//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func fdOpen(fd int) bool {
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)

	return !errors.Is(err, unix.EBADF)
}

func TestPassedFDsAndCloseLater(t *testing.T) {
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(sp[0])
	defer unix.Close(sp[1])

	var pipe [2]int
	if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pipe[0])
	defer unix.Close(pipe[1])

	if err := unix.Sendmsg(sp[0], []byte("R"), unix.UnixRights(pipe[1]), nil, 0); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	oob := make([]byte, unix.CmsgSpace(4*maxPassedFDs))
	n, oobn, _, _, err := unix.Recvmsg(sp[1], buf, oob, unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "R" {
		t.Fatalf("request = %q", buf[:n])
	}

	fds := passedFDs(oob[:oobn])
	if len(fds) != 1 {
		t.Fatalf("passed fds = %v, want one", fds)
	}
	if got := closeLater(fds, 50*time.Millisecond); got != "OK" {
		t.Fatalf("closeLater reply = %q", got)
	}
	if !fdOpen(fds[0]) {
		t.Fatal("passed fd closed before the delay")
	}

	// The passed copy refers to the same pipe as pipe[1].
	if _, err := unix.Write(fds[0], []byte("x")); err != nil {
		t.Fatal(err)
	}
	if n, err := unix.Read(pipe[0], buf); err != nil || n != 1 {
		t.Fatalf("read through the pipe: n=%d err=%v", n, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for fdOpen(fds[0]) {
		if time.Now().After(deadline) {
			t.Fatal("passed fd still open after the delay")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !fdOpen(pipe[1]) {
		t.Fatal("original fd closed with the passed copy")
	}
}

// socketCopies counts the descriptors of this process that refer to the
// socket with inode ino.
func socketCopies(t *testing.T, ino uint64) int {
	t.Helper()

	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf("socket:[%d]", ino)
	n := 0
	for _, e := range entries {
		if link, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && link == want {
			n++
		}
	}

	return n
}

// The orchestrator's close gate (E2B_FW_CLOSE_GATE) passes a socket and then a
// pipe write end in one "R" request, and relies on the keeper closing them in
// that order: the pipe reports EOF only once the keeper's close of the socket
// has returned.
func TestCloseLaterClosesInOrder(t *testing.T) {
	if maxPassedFDs < 2 {
		t.Fatalf("maxPassedFDs = %d, the close gate passes two descriptors", maxPassedFDs)
	}

	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(sp[0])
	defer unix.Close(sp[1])

	sock, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(sock)
	var st unix.Stat_t
	if err := unix.Fstat(sock, &st); err != nil {
		t.Fatal(err)
	}

	var pipe [2]int
	if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pipe[0])

	if err := unix.Sendmsg(sp[0], []byte("R"), unix.UnixRights(sock, pipe[1]), nil, 0); err != nil {
		t.Fatal(err)
	}
	unix.Close(pipe[1])

	buf := make([]byte, 16)
	oob := make([]byte, unix.CmsgSpace(4*maxPassedFDs))
	n, oobn, _, _, err := unix.Recvmsg(sp[1], buf, oob, unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "R" {
		t.Fatalf("request = %q", buf[:n])
	}
	fds := passedFDs(oob[:oobn])
	if len(fds) != 2 {
		t.Fatalf("passed fds = %v, want two", fds)
	}
	if got := socketCopies(t, st.Ino); got != 2 {
		t.Fatalf("socket copies before the close = %d, want 2", got)
	}

	if got := closeLater(fds, 20*time.Millisecond); got != "OK" {
		t.Fatalf("closeLater reply = %q", got)
	}

	// Blocks until the keeper's copy of the write end is closed.
	if n, err := unix.Read(pipe[0], buf); err != nil || n != 0 {
		t.Fatalf("read from the pipe: n=%d err=%v, want EOF", n, err)
	}
	if got := socketCopies(t, st.Ino); got != 1 {
		t.Fatalf("socket copies at EOF = %d, want only the sender's", got)
	}
}

func TestCloseLaterWithoutFDs(t *testing.T) {
	if got := closeLater(nil, time.Millisecond); got == "OK" {
		t.Fatal("closeLater accepted a request without descriptors")
	}
	if fds := passedFDs(nil); fds != nil {
		t.Fatalf("passedFDs(nil) = %v", fds)
	}
}
