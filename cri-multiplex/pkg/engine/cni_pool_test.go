package engine

import (
	"os"
	"path/filepath"
	"testing"
)

// A sandbox that took its network from the pool keeps the pool netns name; restarting cri-multiplex must not tear
// that network down, only the entries nobody uses.
func TestCleanupStaleCNIPoolKeepsNetworksInUse(t *testing.T) {
	netnsDir := t.TempDir()
	for _, name := range []string{"e2b-pool0000000a", "e2b-pool0000000b"} {
		if err := os.WriteFile(filepath.Join(netnsDir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	store, err := NewJSONStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveE2BPod(E2BPodState{
		SandboxID: "running-sandbox",
		CNIRecord: &CNIRecord{
			SandboxID: "pool0000000a",
			NetNSName: "e2b-pool0000000a",
			NetNSPath: filepath.Join(netnsDir, "e2b-pool0000000a"),
		},
	}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeCNIManager{}
	e := &grpcE2BEngine{
		cniConfig:  CNIConfig{NetNSDir: netnsDir, NetNSPrefix: "e2b-"},
		cniManager: fake,
		stateStore: store,
	}

	e.cleanupStaleCNIPool()

	if len(fake.delIDs) != 1 || fake.delIDs[0] != "pool0000000b" {
		t.Fatalf("CNI DEL called for %v, want only the unused entry pool0000000b", fake.delIDs)
	}
}
