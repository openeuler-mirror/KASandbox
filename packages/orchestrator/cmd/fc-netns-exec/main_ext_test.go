//go:build linux

package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const enterMountNSChildEnv = "FC_NETNS_EXEC_TEST_ENTER_MNTNS_CHILD"

// TestEnterMountNS has a thread in a child process with its own mount namespace
// enter the parent's mount namespace and copy a new one from it. It checks that
// a multithreaded Go process gets in with unshare(CLONE_FS) → setns →
// unshare(CLONE_NEWNS), and that the result is neither the child's original
// mount namespace nor the target itself. It needs permission to create a mount
// namespace and is skipped without it.
func TestEnterMountNS(t *testing.T) {
	if target := os.Getenv(enterMountNSChildEnv); target != "" {
		if target != "probe" {
			runEnterMountNSChild(t, target)
		}

		return
	}

	probe := exec.Command("/proc/self/exe", "-test.run=^TestEnterMountNS$")
	probe.Env = append(os.Environ(), enterMountNSChildEnv+"=probe")
	probe.SysProcAttr = &syscall.SysProcAttr{Unshareflags: unix.CLONE_NEWNS}
	if err := probe.Run(); err != nil {
		t.Skipf("cannot create mount namespace: %v", err)
	}

	cmd := exec.Command("/proc/self/exe", "-test.run=^TestEnterMountNS$", "-test.v")
	cmd.Env = append(os.Environ(), enterMountNSChildEnv+"=/proc/"+strconv.Itoa(os.Getpid())+"/ns/mnt")
	cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: unix.CLONE_NEWNS}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		t.Fatalf("child failed: %v", err)
	}
}

func runEnterMountNSChild(t *testing.T, target string) {
	// The thread exits with its changed namespaces: the runtime destroys a
	// thread whose goroutine ends while locked to it.
	runtime.LockOSThread()

	ino := func(path string) uint64 {
		var st unix.Stat_t
		if err := unix.Stat(path, &st); err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}

		return st.Ino
	}
	before, want := ino("/proc/thread-self/ns/mnt"), ino(target)
	if before == want {
		t.Fatalf("child already shares the target mount namespace %d", want)
	}

	if err := enterMountNS(target); err != nil {
		t.Fatalf("enterMountNS: %v", err)
	}

	if got := ino("/proc/thread-self/ns/mnt"); got == before || got == want {
		t.Fatalf("thread mount namespace %d, want a new copy (child %d, target %d)", got, before, want)
	}
	if _, err := os.Getwd(); err != nil {
		t.Fatalf("getwd after entering the mount namespace: %v", err)
	}
}

func TestEnterMountNSMissingPath(t *testing.T) {
	// enterMountNS first calls unshare(CLONE_FS); lock the thread so that it is
	// destroyed when this test's goroutine ends.
	runtime.LockOSThread()
	if err := enterMountNS("/nonexistent/ns/mnt"); err == nil {
		t.Fatal("expected an error for a missing mount namespace path")
	}
}
