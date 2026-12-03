package android

import (
	"reflect"
	"testing"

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
