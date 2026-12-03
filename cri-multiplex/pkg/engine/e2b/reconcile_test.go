package e2b

import (
	"reflect"
	"testing"

	"github.com/cri-multiplex/pkg/engine"
	"github.com/cri-multiplex/pkg/engine/util"
)

// The CNI lease owners are the tracked sandboxes and the persisted ones: a sandbox keeps running when persisting its
// state fails, and a sandbox taken from the pool owns the lease under the pool entry's ID.
func TestCNILeaseOwnersIncludeTrackedAndPersistedPods(t *testing.T) {
	store, err := engine.NewJSONStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := saveE2BPodTo(store, E2BPodState{SandboxID: "stored", CNIRecord: &util.CNIRecord{SandboxID: "stored"}}); err != nil {
		t.Fatal(err)
	}
	e := &Engine{stateStore: store, tracker: newPodTracker()}
	e.tracker.Add("live", &podInfo{sandboxID: "live", state: stateRunning, cniRecord: &util.CNIRecord{SandboxID: "pool0000000c"}})
	e.tracker.Add("no-cni", &podInfo{sandboxID: "no-cni", state: stateRunning})

	owners, err := e.CNILeaseOwners()
	if err != nil {
		t.Fatalf("CNILeaseOwners() error: %v", err)
	}
	if want := map[string]bool{"stored": true, "pool0000000c": true}; !reflect.DeepEqual(owners, want) {
		t.Fatalf("CNILeaseOwners() = %v, want %v", owners, want)
	}
}

// Without a state store the owners cannot be known, so no lease may be released.
func TestCNILeaseOwnersWithoutStateStore(t *testing.T) {
	e := &Engine{tracker: newPodTracker()}
	if _, err := e.CNILeaseOwners(); err == nil {
		t.Fatal("CNILeaseOwners() without a state store returned no error")
	}
}

func TestCNILeasePendingFollowsPendingNetNS(t *testing.T) {
	fake := &fakeCNIManager{}
	e := &Engine{cniManager: fake}
	e.markPendingNetNS(fake.NetNSName("creating"))

	if !e.CNILeasePending("creating") {
		t.Fatal("lease of a sandbox being created is not pending")
	}
	if e.CNILeasePending("other") {
		t.Fatal("lease of another sandbox is pending")
	}
}
