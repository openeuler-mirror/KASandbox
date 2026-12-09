//go:build linux

package cube

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestGuestKillScriptStopsMatchingProcess(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip(err)
	}
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip(err)
	}
	cmd := exec.Command("bash", "-c", "sleep 30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	script := guestKillScript(cmd.Process.Pid, "sleep 30")
	if out, err := exec.Command("bash", "-c", script).CombinedOutput(); err != nil {
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", cmd.Process.Pid))
		t.Fatalf("script: %v %s cmdline=%q", err, out, raw)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("matching process still running")
	}
}

func TestGuestKillScriptLeavesUnrelatedProcess(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip(err)
	}
	cmd := exec.Command("sleep", "31")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	script := guestKillScript(cmd.Process.Pid, "sleep 30")
	err := exec.Command("bash", "-c", script).Run()
	if err == nil || !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("err = %v", err)
	}
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal("unrelated process was killed")
	}
}
