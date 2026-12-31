package android

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cri-multiplex/pkg/engine"
	"github.com/cri-multiplex/pkg/engine/util"
)

// The CNI lease owners are the recorded sandboxes and the persisted ones: a sandbox keeps running when persisting
// its state fails.
func TestCNILeaseOwnersIncludeRecordedAndPersistedPods(t *testing.T) {
	store := newCleanupTestStore(t)
	if err := saveAndroidPodTo(store, AndroidPodState{SandboxID: "stored", CNIRecord: &util.CNIRecord{SandboxID: "stored"}}); err != nil {
		t.Fatal(err)
	}
	e := &Engine{stateStore: store, pods: map[string]*AndroidSandboxRecord{
		"live":   {CRISandboxID: "live", CNIRecord: &util.CNIRecord{SandboxID: "live"}},
		"no-cni": {CRISandboxID: "no-cni"},
	}}

	owners, err := e.CNILeaseOwners()
	if err != nil {
		t.Fatalf("CNILeaseOwners() error: %v", err)
	}
	if want := map[string]bool{"stored": true, "live": true}; !reflect.DeepEqual(owners, want) {
		t.Fatalf("CNILeaseOwners() = %v, want %v", owners, want)
	}
}

// A restarted cri-multiplex has to release the leases its previous run left behind before any android sandbox is
// created, while the CNI manager is still nil: the release creates it.
func TestReleaseStaleCNILeasesBeforeFirstSandbox(t *testing.T) {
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
	conf := `{"cniVersion":"1.0.0","name":"test-net","plugins":[{"type":"fake-bridge",` +
		`"ipam":{"type":"host-local","dataDir":"` + filepath.Dir(leaseDir) + `"}}]}`
	lease := filepath.Join(leaseDir, "10.0.0.4")
	for path, content := range map[string]string{
		filepath.Join(binDir, "fake-bridge"):       plugin,
		filepath.Join(confDir, "10-test.conflist"): conf,
		lease: "gone\r\neth0",
	} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e := &Engine{cfg: Config{CNI: util.CNIConfig{
		Enabled: true, ConfDir: confDir, BinDir: binDir, NetNSDir: netnsDir, NetNSPrefix: "android-",
	}}}

	released, err := e.ReleaseStaleCNILeases(context.Background(), func(string) bool { return false },
		func() (map[string]bool, error) { return map[string]bool{}, nil }, false)
	if err != nil || released != 1 {
		t.Fatalf("ReleaseStaleCNILeases() = %d, %v; want 1, nil", released, err)
	}
	if _, err := os.Stat(lease); !os.IsNotExist(err) {
		t.Fatalf("lease left by the previous run is still present (stat error %v)", err)
	}
	if e.currentCNIManager() == nil {
		t.Fatal("CNI manager was not created")
	}
}

// scanHookStore runs during once, right after the records have been read.
type scanHookStore struct {
	engine.StateStore
	during func()
}

func (s *scanHookStore) LoadBackendState(path string, dst any) (bool, error) {
	ok, err := s.StateStore.LoadBackendState(path, dst)
	if during := s.during; during != nil {
		s.during = nil
		during()
	}
	return ok, err
}

// The orphan scan keeps the netns of a sandbox that is created during the scan, also when an earlier sandbox of the
// same pod, whose netns had the same name, is removed first, and of a sandbox that only the process has a record of.
func TestOrphanNetNSScanKeepsLiveSandboxes(t *testing.T) {
	const id, name = "uid-a", "android-uid-a"
	record := func(e *Engine) {
		e.mu.Lock()
		e.pods[id] = &AndroidSandboxRecord{CRISandboxID: id, CNIRecord: &util.CNIRecord{SandboxID: id, NetNSName: name}}
		e.persistPodLocked(id)
		e.mu.Unlock()
	}
	for _, tc := range []struct {
		name           string
		before, during func(*Engine)
	}{
		{"creation ends", func(e *Engine) { e.markPendingSandbox(id) }, func(e *Engine) { record(e); e.unmarkPendingSandbox(id) }},
		{"created again", func(*Engine) {}, func(e *Engine) { e.markPendingSandbox(id) }},
		{"only in memory", func(e *Engine) { e.stateStore = nil; record(e) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &scanHookStore{StateStore: newCleanupTestStore(t)}
			e := newCleanupTestEngine(t, Config{
				Deps: engine.Deps{Store: store},
				CNI:  util.CNIConfig{Enabled: true, NetNSDir: t.TempDir()},
			})
			if err := os.WriteFile(filepath.Join(e.cfg.CNI.NetNSDir, name), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			e.hostOps.DeleteNamedNetNS = func(name string) error {
				t.Errorf("deleted netns %s of a live sandbox", name)
				return nil
			}
			tc.before(e)
			if tc.during != nil {
				store.during = func() { tc.during(e) }
			}
			if err := e.reconcileOrphanNetNS(engine.ReconcileOptions{}); err != nil {
				t.Fatal(err)
			}
			if store.during != nil {
				t.Error("the records were not read")
			}
		})
	}
}
