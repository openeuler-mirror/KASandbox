package util

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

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
