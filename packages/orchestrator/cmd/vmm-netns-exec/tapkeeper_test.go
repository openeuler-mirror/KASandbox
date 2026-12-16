//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// passFDs passes fds over a socket pair as an "R" request does and returns the copies received.
func passFDs(t *testing.T, fds ...int) []int {
	t.Helper()
	sp, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(sp[0])
	defer unix.Close(sp[1])
	if err := unix.Sendmsg(sp[0], []byte("R"), unix.UnixRights(fds...), nil, 0); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	oob := make([]byte, unix.CmsgSpace(4*maxPassedFDs))
	n, oobn, _, _, err := unix.Recvmsg(sp[1], buf, oob, unix.MSG_CMSG_CLOEXEC)
	if err != nil || n != 1 {
		t.Fatalf("receive the request: n=%d err=%v", n, err)
	}
	passed := passedFDs(oob[:oobn])
	if len(passed) != len(fds) {
		t.Fatalf("passed fds = %v, want %d", passed, len(fds))
	}

	return passed
}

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

// The close gate (E2B_FW_STICKY_CONN) passes a socket and a pipe write end and relies on this close order.
func TestCloseLaterClosesInOrder(t *testing.T) {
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
	fds := passFDs(t, sock, pipe[1])
	unix.Close(pipe[1])
	if got := closeLater(fds, 50*time.Millisecond); got != "OK" {
		t.Fatalf("closeLater reply = %q", got)
	}
	if got := socketCopies(t, st.Ino); got != 2 {
		t.Fatalf("socket copies before the delay = %d, want 2", got)
	}
	buf := make([]byte, 1)
	if n, err := unix.Read(pipe[0], buf); err != nil || n != 0 {
		t.Fatalf("read from the pipe: n=%d err=%v, want EOF", n, err)
	}
	if got := socketCopies(t, st.Ino); got != 1 {
		t.Fatalf("socket copies at EOF = %d, want only the sender's", got)
	}
	if got := closeLater(nil, time.Millisecond); got == "OK" {
		t.Fatal("closeLater accepted a request without descriptors")
	}
	if fds := passedFDs(nil); fds != nil {
		t.Fatalf("passedFDs(nil) = %v", fds)
	}
}
