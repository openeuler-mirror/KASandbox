//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const prepareVMChildEnv = "FC_NETNS_EXEC_TEST_PREPARE_VM_CHILD"

func TestPrepareVMValidate(t *testing.T) {
	t.Run("missing flags", func(t *testing.T) {
		p := &prepareVMArgs{}
		if err := p.validate(); err == nil {
			t.Fatal("expected error for empty args")
		}
	})

	t.Run("complete flags", func(t *testing.T) {
		p := &prepareVMArgs{
			sandboxDir: "/fc-vm",
			rootfsSrc:  "/dev/nbd0",
			rootfsName: "rootfs.ext4",
			kernelSrc:  "/fc-kernels/vmlinux",
			kernelDir:  "kernel",
			kernelName: "vmlinux.bin",
		}
		if err := p.validate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

// TestPrepareVMRun runs the whole preparation chain in a separate mount
// namespace and checks that the tmpfs mount and the two symlinks match the V2
// start script layout. It needs permission to create a mount namespace and is
// skipped without it.
func TestPrepareVMRun(t *testing.T) {
	switch os.Getenv(prepareVMChildEnv) {
	case "1":
		runPrepareVMChild(t)

		return
	case "probe":
		return
	}

	// Probe mount namespace permission with an empty child first, so the test
	// process's own namespace is never touched
	probe := exec.Command("/proc/self/exe", "-test.run=TestPrepareVMRun")
	probe.Env = append(os.Environ(), prepareVMChildEnv+"=probe")
	probe.SysProcAttr = &syscall.SysProcAttr{Unshareflags: unix.CLONE_NEWNS}
	if err := probe.Run(); err != nil {
		t.Skipf("cannot create mount namespace: %v", err)
	}

	cmd := exec.Command("/proc/self/exe", "-test.run=TestPrepareVMRun")
	cmd.Env = append(os.Environ(), prepareVMChildEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: unix.CLONE_NEWNS}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		t.Fatalf("child failed: %v", err)
	}
}

func runPrepareVMChild(t *testing.T) {
	base := t.TempDir()
	sandboxDir := filepath.Join(base, "sandbox")

	rootfsSrc := filepath.Join(base, "rootfs.ext4")
	kernelSrc := filepath.Join(base, "vmlinux")
	for _, f := range []string{rootfsSrc, kernelSrc} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	p := &prepareVMArgs{
		sandboxDir: sandboxDir,
		rootfsSrc:  rootfsSrc,
		rootfsName: "rootfs.ext4",
		kernelSrc:  kernelSrc,
		kernelDir:  "kernel",
		kernelName: "vmlinux.bin",
	}
	if err := p.run(); err != nil {
		t.Fatalf("prepare-vm run: %v", err)
	}
	// Unmount the tmpfs, or t.TempDir's RemoveAll fails on the busy mount point
	defer func() {
		if err := unix.Unmount(sandboxDir, 0); err != nil {
			t.Fatalf("unmount sandbox dir: %v", err)
		}
	}()

	// The tmpfs is mounted on sandboxDir
	var st unix.Statfs_t
	if err := unix.Statfs(sandboxDir, &st); err != nil {
		t.Fatal(err)
	}
	if st.Type != unix.TMPFS_MAGIC {
		t.Fatalf("sandbox dir is not tmpfs, f_type=%#x", st.Type)
	}

	// The rootfs link is at the tmpfs root
	rootfsDst := filepath.Join(sandboxDir, "rootfs.ext4")
	if target, err := os.Readlink(rootfsDst); err != nil || target != rootfsSrc {
		t.Fatalf("rootfs link: target=%q err=%v", target, err)
	}

	// The kernel directory is inside the tmpfs, with its link
	kernelDst := filepath.Join(sandboxDir, "kernel", "vmlinux.bin")
	if target, err := os.Readlink(kernelDst); err != nil || target != kernelSrc {
		t.Fatalf("kernel link: target=%q err=%v", target, err)
	}
}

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
