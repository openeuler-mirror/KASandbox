package util

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// newNetNSTestManager returns a manager whose plugin assigns 192.0.2.2 and an ID for a netns of this test.
func newNetNSTestManager(t *testing.T) (*CNIManager, string) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("needs root to create network namespaces")
	}
	if err := OnNetNSThread(func() error { _, err := netns.New(); return err }); err != nil {
		t.Skipf("cannot create network namespaces: %v", err)
	}
	m, _ := newLeaseTestManager(t)
	plugin := `#!/bin/sh
[ "$CNI_COMMAND" = ADD ] && echo '{"cniVersion":"1.0.0","ips":[{"address":"192.0.2.2/24"}]}'
exit 0
`
	if err := os.WriteFile(filepath.Join(m.binDir, "fake-bridge"), []byte(plugin), 0o755); err != nil {
		t.Fatal(err)
	}
	id := filepath.Base(filepath.Dir(t.TempDir())) // has a random part, so that runs do not share a netns
	t.Cleanup(func() { _ = DeleteNamedNetNS(m.NetNSName(id)) })
	return m, id
}

// threadsInHostNetNS reports whether all threads of the process are in the netns of the caller.
func threadsInHostNetNS(t *testing.T) bool {
	t.Helper()
	host, err := os.Readlink("/proc/thread-self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	links, err := filepath.Glob("/proc/self/task/*/ns/net")
	if err != nil || len(links) == 0 {
		t.Fatalf("list threads: %v, %v", links, err)
	}
	for _, link := range links {
		if ns, err := os.Readlink(link); err == nil && ns != host {
			return false
		}
	}
	return true
}

var netnsTestPod = &runtime.PodSandboxConfig{Metadata: &runtime.PodSandboxMetadata{Name: "pod"}}

func TestAddCreatesNetNSWithLoopbackUp(t *testing.T) {
	m, id := newNetNSTestManager(t)
	rec, err := m.Add(context.Background(), id, netnsTestPod)
	if err != nil {
		t.Fatal(err)
	}
	ns, err := netns.GetFromName(rec.NetNSName)
	if err != nil {
		t.Fatal(err)
	}
	defer ns.Close()
	h, err := netlink.NewHandleAt(ns)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if lo, err := h.LinkByName("lo"); err != nil || lo.Attrs().Flags&net.FlagUp == 0 {
		t.Errorf("loopback of the new netns: %+v, %v; want up", lo, err)
	}
	if !threadsInHostNetNS(t) {
		t.Error("ADD left a thread in another netns")
	}
	if err := m.Del(context.Background(), rec, nil); err != nil {
		t.Errorf("Del() = %v", err)
	}
	if _, err := os.Stat(filepath.Join(netnsDir, rec.NetNSName)); !os.IsNotExist(err) {
		t.Errorf("netns still exists after DEL: %v", err)
	}
}

// The file of an interrupted create has no mount. It makes ADD fail until it is deleted, and the failed ADD must not
// leave its thread in the unnamed netns that it already switched to.
func TestNetNSFileWithoutMount(t *testing.T) {
	m, id := newNetNSTestManager(t)
	path := filepath.Join(netnsDir, m.NetNSName(id))
	if err := os.WriteFile(path, nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Add(context.Background(), id, netnsTestPod); !errors.Is(err, os.ErrExist) {
		t.Fatalf("Add() = %v, want ErrExist", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("ADD removed a netns that it did not create: %v", err)
	}
	if !threadsInHostNetNS(t) {
		t.Error("failed ADD left a thread in another netns")
	}
	if err := DeleteNamedNetNS(m.NetNSName(id)); err != nil {
		t.Errorf("DeleteNamedNetNS() = %v", err)
	}
	if err := DeleteNamedNetNS(m.NetNSName(id)); !errors.Is(err, unix.ENOENT) {
		t.Errorf("second DeleteNamedNetNS() = %v, want ENOENT", err)
	}
	if _, err := m.Add(context.Background(), id, netnsTestPod); err != nil {
		t.Errorf("Add() after the file is gone: %v", err)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", path)
}

// With a hung shell plugin that spawns a child (no exec), cancelling the rollback parent aborts ADD or rollback DEL
// promptly instead of blocking on grandchild pipes or CNIDelTimeout, and leaves the netns for next startup cleanup.
func TestAddWithRollbackContextStopsPromptlyOnHungPlugin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		script   func(marker, cmdLog string) string
		wantCmds string
		wantErr  error
	}{
		{
			name: "hung-add",
			script: func(marker, cmdLog string) string {
				return "#!/bin/sh\necho \"$CNI_COMMAND\" >> " + cmdLog + "\n: > " + marker + "\nsleep 60\n"
			},
			wantCmds: "ADD",
			wantErr:  context.Canceled,
		},
		{
			name: "hung-rollback-del",
			script: func(marker, cmdLog string) string {
				return "#!/bin/sh\necho \"$CNI_COMMAND\" >> " + cmdLog + "\n[ \"$CNI_COMMAND\" = ADD ] && exit 1\n: > " + marker + "\nsleep 60\n"
			},
			wantCmds: "ADD\nDEL",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, id := newNetNSTestManager(t)
			tmp := t.TempDir()
			marker, cmdLog := filepath.Join(tmp, "started"), filepath.Join(tmp, "cmds.log")
			if err := os.WriteFile(filepath.Join(m.binDir, "fake-bridge"), []byte(tc.script(marker, cmdLog)), 0o755); err != nil {
				t.Fatal(err)
			}
			poolCtx, poolCancel := context.WithCancel(context.Background())
			defer poolCancel()
			addCtx, addCancel := context.WithTimeout(WithRollbackContext(poolCtx), 10*time.Second)
			defer addCancel()

			done := make(chan error, 1)
			go func() { _, err := m.Add(addCtx, id, netnsTestPod); done <- err }()
			waitForFile(t, marker)
			cancelAt := time.Now()
			poolCancel()

			select {
			case err := <-done:
				if elapsed := time.Since(cancelAt); elapsed > 2*time.Second {
					t.Fatalf("Add() took %v after cancel, want prompt exit", elapsed)
				}
				if err == nil || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
					t.Fatalf("Add() = %v, want %v", err, tc.wantErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Add() did not return after cancel")
			}
			if got, err := os.ReadFile(cmdLog); err != nil || strings.TrimSpace(string(got)) != tc.wantCmds {
				t.Errorf("plugin commands = %q (err=%v), want %q", strings.TrimSpace(string(got)), err, tc.wantCmds)
			}
			if _, err := os.Stat(filepath.Join(netnsDir, m.NetNSName(id))); err != nil {
				t.Errorf("netns file should remain for next startup cleanup: %v", err)
			}
		})
	}
}

// When ADD hits its own deadline while the rollback parent is still alive, Add returns DeadlineExceeded and runs DEL.
func TestAddTimesOutHungPluginAndRollsBack(t *testing.T) {
	m, id := newNetNSTestManager(t)
	cmdLog := filepath.Join(t.TempDir(), "cmds.log")
	plugin := "#!/bin/sh\necho \"$CNI_COMMAND\" >> " + cmdLog + "\n[ \"$CNI_COMMAND\" = ADD ] && sleep 60\nexit 0\n"
	if err := os.WriteFile(filepath.Join(m.binDir, "fake-bridge"), []byte(plugin), 0o755); err != nil {
		t.Fatal(err)
	}
	poolCtx, poolCancel := context.WithCancel(context.Background())
	defer poolCancel()
	addCtx, addCancel := context.WithTimeout(WithRollbackContext(poolCtx), 400*time.Millisecond)
	defer addCancel()

	start := time.Now()
	_, err := m.Add(addCtx, id, netnsTestPod)
	if time.Since(start) > 2*time.Second || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Add() = %v in %v, want DeadlineExceeded near 400ms", err, time.Since(start))
	}
	if got, err := os.ReadFile(cmdLog); err != nil || strings.TrimSpace(string(got)) != "ADD\nDEL" {
		t.Errorf("plugin commands = %q (err=%v), want ADD then DEL", strings.TrimSpace(string(got)), err)
	}
	if _, err := os.Stat(filepath.Join(netnsDir, m.NetNSName(id))); !os.IsNotExist(err) {
		t.Errorf("netns file still exists after rollback DEL: %v", err)
	}
}

// Del must kill a hung shell plugin's process group on timeout and preserve context.DeadlineExceeded
// even if the plugin emitted a "not found" message before hanging.
func TestDelTimesOutHungShellPlugin(t *testing.T) {
	m, id := newNetNSTestManager(t)
	plugin := "#!/bin/sh\necho 'not found' >&2\nsleep 60\n"
	if err := os.WriteFile(filepath.Join(m.binDir, "fake-bridge"), []byte(plugin), 0o755); err != nil {
		t.Fatal(err)
	}
	delCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := m.Del(delCtx, &CNIRecord{SandboxID: id, NetNSName: m.NetNSName(id)}, netnsTestPod)
	if time.Since(start) > 2*time.Second || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Del() = %v in %v, want DeadlineExceeded near 200ms", err, time.Since(start))
	}
}
