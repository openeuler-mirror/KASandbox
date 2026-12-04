package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/containernetworking/cni/libcni"
)

// newLeaseTestManager builds a CNIManager whose only plugin is a shell script that, on DEL, removes the lease files
// owned by CNI_CONTAINERID, the way host-local does. It returns the manager and its lease directory.
func newLeaseTestManager(t *testing.T) (*CNIManager, string) {
	t.Helper()
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	netnsDir := filepath.Join(root, "netns")
	leaseDir := filepath.Join(root, "leases", "test-net")
	for _, d := range []string{binDir, netnsDir, leaseDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	plugin := "#!/bin/sh\n" +
		"if [ \"$CNI_COMMAND\" = DEL ]; then\n" +
		"  for f in " + leaseDir + "/*; do\n" +
		"    [ -f \"$f\" ] || continue\n" +
		"    if [ \"$(head -n1 \"$f\" | tr -d '\\r')\" = \"$CNI_CONTAINERID\" ]; then rm -f \"$f\"; fi\n" +
		"  done\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "fake-bridge"), []byte(plugin), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := `{"cniVersion":"1.0.0","name":"test-net","plugins":[{"type":"fake-bridge",` +
		`"ipam":{"type":"host-local","dataDir":"` + filepath.Dir(leaseDir) + `"}}]}`
	netConfig, err := libcni.ConfListFromBytes([]byte(conf))
	if err != nil {
		t.Fatal(err)
	}
	return &CNIManager{
		binDir:    binDir,
		ifName:    "eth0",
		netNSDir:  netnsDir,
		prefix:    "e2b-",
		cniConfig: libcni.NewCNIConfigWithCacheDir([]string{binDir}, filepath.Join(root, "cache"), nil),
		netConfig: netConfig,
	}, leaseDir
}

func writeLeases(t *testing.T, dir string, leases map[string]string) {
	t.Helper()
	for name, content := range leases {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReleaseStaleLeases(t *testing.T) {
	m, leaseDir := newLeaseTestManager(t)
	writeLeases(t, leaseDir, map[string]string{
		"10.0.0.2":           "live\r\neth0",
		"10.0.0.3":           "creating\r\neth0",
		"10.0.0.4":           "gone\r\neth0",
		"10.0.0.5":           "other-if\r\neth1",
		"last_reserved_ip.0": "10.0.0.5",
		"lock":               "",
	})
	pending := func(id string) bool { return id == "creating" }
	inUse := func() (map[string]bool, error) { return map[string]bool{"live": true}, nil }

	released, err := m.ReleaseStaleLeases(context.Background(), pending, inUse, false)
	if err != nil {
		t.Fatalf("ReleaseStaleLeases() error: %v", err)
	}
	if released != 1 {
		t.Fatalf("released %d leases, want 1", released)
	}
	for name, want := range map[string]bool{
		"10.0.0.2": true, "10.0.0.3": true, "10.0.0.4": false, "10.0.0.5": true, "last_reserved_ip.0": true, "lock": true,
	} {
		if _, err := os.Stat(filepath.Join(leaseDir, name)); (err == nil) != want {
			t.Errorf("lease file %s present = %v, want %v", name, err == nil, want)
		}
	}
}

// A pending owner is checked before the in-use state is loaded; an owner seen as pending is never released even
// if the state loaded afterwards does not list it yet.
func TestReleaseStaleLeasesChecksPendingFirst(t *testing.T) {
	m, leaseDir := newLeaseTestManager(t)
	writeLeases(t, leaseDir, map[string]string{"10.0.0.7": "creating\r\neth0"})
	loaded := false
	inUse := func() (map[string]bool, error) { loaded = true; return map[string]bool{}, nil }

	released, err := m.ReleaseStaleLeases(context.Background(), func(string) bool { return true }, inUse, false)
	if err != nil || released != 0 {
		t.Fatalf("ReleaseStaleLeases() = %d, %v; want 0, nil", released, err)
	}
	if loaded {
		t.Fatal("in-use state was loaded although every lease owner was pending")
	}
	if _, err := os.Stat(filepath.Join(leaseDir, "10.0.0.7")); err != nil {
		t.Fatalf("lease of a pending owner was removed: %v", err)
	}
}

func TestReleaseStaleLeasesDryRun(t *testing.T) {
	m, leaseDir := newLeaseTestManager(t)
	writeLeases(t, leaseDir, map[string]string{"10.0.0.4": "gone\r\neth0"})
	inUse := func() (map[string]bool, error) { return map[string]bool{}, nil }

	released, err := m.ReleaseStaleLeases(context.Background(), func(string) bool { return false }, inUse, true)
	if err != nil || released != 0 {
		t.Fatalf("ReleaseStaleLeases(dryRun) = %d, %v; want 0, nil", released, err)
	}
	if _, err := os.Stat(filepath.Join(leaseDir, "10.0.0.4")); err != nil {
		t.Fatalf("dry run removed a lease: %v", err)
	}
}

// A restarted cri-multiplex has to release the leases its previous run left behind before any android sandbox is
// created, while the android CNI manager is still nil: the reconcile creates it.
func TestReconcileCNILeasesBeforeFirstAndroidSandbox(t *testing.T) {
	root := t.TempDir()
	confDir, binDir, netnsDir := filepath.Join(root, "conf"), filepath.Join(root, "bin"), filepath.Join(root, "netns")
	leaseDir := filepath.Join(root, "leases", "test-net")
	for _, d := range []string{confDir, binDir, netnsDir, leaseDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// On DEL the plugin removes the leases owned by CNI_CONTAINERID, the way host-local does.
	plugin := "#!/bin/sh\n" +
		"if [ \"$CNI_COMMAND\" = DEL ]; then\n" +
		"  for f in " + leaseDir + "/*; do\n" +
		"    [ -f \"$f\" ] || continue\n" +
		"    if [ \"$(head -n1 \"$f\" | tr -d '\\r')\" = \"$CNI_CONTAINERID\" ]; then rm -f \"$f\"; fi\n" +
		"  done\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "fake-bridge"), []byte(plugin), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := `{"cniVersion":"1.0.0","name":"test-net","plugins":[{"type":"fake-bridge",` +
		`"ipam":{"type":"host-local","dataDir":"` + filepath.Dir(leaseDir) + `"}}]}`
	if err := os.WriteFile(filepath.Join(confDir, "10-test.conflist"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	writeLeases(t, leaseDir, map[string]string{"10.0.0.4": "gone\r\neth0"})
	a := &AndroidEngine{
		cfg: AndroidConfig{CNI: CNIConfig{
			Enabled: true, ConfDir: confDir, BinDir: binDir, NetNSDir: netnsDir, NetNSPrefix: "android-",
		}},
		pods: map[string]*AndroidSandboxRecord{},
	}
	m := &CleanupManager{stateStore: newCleanupTestStore(t), android: a}

	if err := m.reconcileCNILeases(context.Background()); err != nil {
		t.Fatalf("reconcileCNILeases() error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(leaseDir, "10.0.0.4")); !os.IsNotExist(err) {
		t.Fatalf("lease left by the previous run is still present (stat error %v)", err)
	}
	if a.currentCNIManager() == nil {
		t.Fatal("android CNI manager was not created")
	}
}
