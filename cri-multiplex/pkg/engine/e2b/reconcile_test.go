package e2b

import (
	"os"
	"path/filepath"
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

// handoverStore runs created once, right after the records have been read.
type handoverStore struct {
	engine.StateStore
	created func()
}

func (s *handoverStore) LoadBackendState(path string, dst any) (bool, error) {
	ok, err := s.StateStore.LoadBackendState(path, dst)
	if created := s.created; created != nil {
		s.created = nil
		created()
	}
	return ok, err
}

// The orphan scan keeps the netns of a sandbox whose creation ends or, after an earlier sandbox of the same pod has been
// removed, begins during the scan, and of a sandbox that only the tracker knows, as without a state directory.
func TestOrphanNetNSScanKeepsLiveSandboxes(t *testing.T) {
	const name = "e2b-pool0000000a"
	pod := &podInfo{sandboxID: "uid-a", state: stateRunning, cniRecord: &util.CNIRecord{SandboxID: "pool0000000a", NetNSName: name}}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *Engine)
	}{
		{"created during the scan", func(t *testing.T, e *Engine) {
			e.markPendingNetNS(name)
			e.stateStore = &handoverStore{StateStore: newTestStateStore(t), created: func() {
				e.tracker.Add(pod.sandboxID, pod)
				e.persistPodState(pod)
				e.unmarkPendingNetNS(name)
			}}
		}},
		{"created again during the scan", func(t *testing.T, e *Engine) {
			e.stateStore = &handoverStore{StateStore: newTestStateStore(t), created: func() { e.markPendingNetNS(name) }}
		}},
		{"tracked only", func(_ *testing.T, e *Engine) { e.tracker.Add(pod.sandboxID, pod) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
			e.cniConfig = util.CNIConfig{Enabled: true, NetNSDir: t.TempDir()}
			if err := os.WriteFile(filepath.Join(e.cniConfig.NetNSDir, name), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			e.hostOps.DeleteNamedNetNS = func(name string) error {
				t.Errorf("deleted netns %s of a live sandbox", name)
				return nil
			}
			tc.setup(t, e)
			if err := e.reconcileOrphanNetNS(engine.ReconcileOptions{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
