package e2b

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cri-multiplex/pkg/engine"
	"github.com/cri-multiplex/pkg/engine/util"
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
	store, err := engine.NewJSONStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := saveE2BPodTo(store, E2BPodState{
		SandboxID: "running-sandbox",
		CNIRecord: &util.CNIRecord{
			SandboxID: "pool0000000a",
			NetNSName: "e2b-pool0000000a",
			NetNSPath: filepath.Join(netnsDir, "e2b-pool0000000a"),
		},
	}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeCNIManager{}
	e := &Engine{
		cniConfig:  util.CNIConfig{NetNSDir: netnsDir, NetNSPrefix: "e2b-"},
		cniManager: fake,
		stateStore: store,
	}

	e.cleanupStaleCNIPool()

	if len(fake.delIDs) != 1 || fake.delIDs[0] != "pool0000000b" {
		t.Fatalf("CNI DEL called for %v, want only the unused entry pool0000000b", fake.delIDs)
	}
}

// Every DEL that no request bounds has a deadline of its own: a hung plugin must not hold the lock of a sandbox, or
// the start of the process, forever.
func TestCNIDelIsBounded(t *testing.T) {
	for name, run := range map[string]func(*Engine, *fakeSandboxServiceClient){
		"create fails": func(e *Engine, client *fakeSandboxServiceClient) {
			client.createErr = errors.New("create failed")
			_, _ = e.RunPodSandbox(context.Background(), e2bRunReq("uid-a"))
		},
		"stale record": func(e *Engine, _ *fakeSandboxServiceClient) {
			e.cleanupStalePodResources(&podInfo{sandboxID: "uid-a", cniRecord: &util.CNIRecord{SandboxID: "uid-a"}})
		},
		"pool drain": func(e *Engine, _ *fakeSandboxServiceClient) {
			e.cniPoolStop, e.cniPoolReady = make(chan struct{}), make(chan *util.CNIRecord, 1)
			e.cniPoolReady <- &util.CNIRecord{SandboxID: "pool0000000a"}
			e.stopCNIPool()
		},
	} {
		t.Run(name, func(t *testing.T) {
			client, cni := &fakeSandboxServiceClient{}, &fakeCNIManager{}
			e := newTestGRPCE2BEngine(client)
			e.cniConfig.Enabled, e.cniManager = true, cni
			run(e, client)
			if cni.delCalls != 1 || cni.unbounded != 0 {
				t.Errorf("DEL calls = %d, without a deadline = %d; want 1, 0", cni.delCalls, cni.unbounded)
			}
		})
	}
}

// With a hung plugin the startup cleanup gives up after one timeout and leaves the rest to the reconcile.
func TestCleanupStaleCNIPoolStopsAtHungPlugin(t *testing.T) {
	netnsDir := t.TempDir()
	for _, name := range []string{"e2b-pool0000000a", "e2b-pool0000000b"} {
		if err := os.WriteFile(filepath.Join(netnsDir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cni := &fakeCNIManager{delErr: context.DeadlineExceeded}
	e := &Engine{cniConfig: util.CNIConfig{NetNSDir: netnsDir}, cniManager: cni}

	e.cleanupStaleCNIPool()

	if cni.delCalls != 1 || cni.unbounded != 0 {
		t.Errorf("DEL calls = %d, without a deadline = %d; want 1, 0", cni.delCalls, cni.unbounded)
	}
}
