package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOrphanedKVSlots(t *testing.T) {
	self, err := currentProcessIdentity()
	require.NoError(t, err)
	dead := processIdentity{pid: self.pid, startTime: self.startTime + 1}

	owners := map[string]processIdentity{"ns-3": self, "ns-5": dead}
	readOwner := func(name string) (processIdentity, bool, error) {
		if name == "ns-9" {
			return processIdentity{}, false, errors.New("unreadable marker")
		}
		id, found := owners[name]

		return id, found, nil
	}

	orphaned, unowned := orphanedKVSlots(
		[]string{"node-a/3", "node-a/5", "node-a/7", "node-a/9", "node-a/x", "node-b/5"}, "node-a", readOwner)

	assert.Equal(t, []int{5}, orphaned, "only the slot whose owner process is gone is orphaned")
	assert.Equal(t, 1, unowned, "a key without an owner marker is counted and kept")
}

// TestStorageKVReclaimsOrphanedSlots needs a real Consul: it runs only with E2B_TEST_CONSUL=1 and the Consul address
// and CONSUL_TOKEN the orchestrator uses. It writes owner markers under /run/e2b-netslots, so run it in a private
// mount namespace with tmpfs on /run/e2b-netslots and /run/netns. The host network is never touched: the network
// teardown is replaced.
func TestStorageKVReclaimsOrphanedSlots(t *testing.T) {
	if os.Getenv("E2B_TEST_CONSUL") != "1" {
		t.Skip("set E2B_TEST_CONSUL=1 to run against Consul")
	}
	ctx := context.Background()
	var mu sync.Mutex
	removed := map[int]bool{}
	saved := removeKVSlotNetwork
	removeKVSlotNetwork = func(s *Slot) error {
		mu.Lock()
		defer mu.Unlock()
		removed[s.Idx] = true

		return nil
	}
	t.Cleanup(func() { removeKVSlotNetwork = saved })

	nodeID := fmt.Sprintf("kv-reclaim-test-%d", time.Now().UnixNano())
	first, err := NewStorageKV(ctx, nodeID, Config{})
	require.NoError(t, err)
	kv := first.consulClient.KV()
	t.Cleanup(func() { _, _ = kv.DeleteTree(nodeID+"/", nil) })

	var slots []*Slot
	for range 3 {
		slot, err := first.Acquire(ctx)
		require.NoError(t, err)
		slots = append(slots, slot)
	}

	// The first orchestrator "dies" without releasing: its markers now name a process that no longer exists,
	// except one slot that a live process still holds.
	dead := processIdentity{pid: first.self.pid, startTime: first.self.startTime + 1}
	require.NoError(t, writeSlotOwner(slots[0].NamespaceID(), dead))
	require.NoError(t, writeSlotOwner(slots[1].NamespaceID(), dead))
	require.NoError(t, writeSlotOwner(slots[2].NamespaceID(), first.self))

	_, err = NewStorageKV(ctx, nodeID, Config{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		keys, _, err := kv.Keys(nodeID+"/", "", nil)
		return err == nil && len(keys) == 1
	}, 10*time.Second, 100*time.Millisecond, "the two orphaned slot keys are deleted")

	keys, _, err := kv.Keys(nodeID+"/", "", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{first.getKVKey(slots[2].Idx)}, keys, "the slot of the live owner is kept")
	mu.Lock()
	assert.True(t, removed[slots[0].Idx] && removed[slots[1].Idx] && !removed[slots[2].Idx])
	mu.Unlock()
	for i, want := range []bool{false, false, true} {
		_, found, err := readSlotOwner(slots[i].NamespaceID())
		require.NoError(t, err)
		assert.Equal(t, want, found, "owner marker of slot %d", slots[i].Idx)
	}
}
