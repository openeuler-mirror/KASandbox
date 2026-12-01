package network

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	consulApi "github.com/hashicorp/consul/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKVSlotOwnerRoundTrip(t *testing.T) {
	t.Parallel()

	owner := kvSlotOwner{proc: processIdentity{pid: 42, startTime: 7}, bootID: "b1"}
	got, ok := parseKVSlotOwner([]byte(owner.String()))
	require.True(t, ok)
	assert.Equal(t, owner, got)

	for _, value := range []string{"", "42 7", "x 7 b1", "42 x b1", "42 7 b1 extra"} {
		_, ok := parseKVSlotOwner([]byte(value))
		assert.False(t, ok, "value %q", value)
	}
}

func TestOrphanedKVSlots(t *testing.T) {
	t.Parallel()

	self, err := currentKVSlotOwner()
	require.NoError(t, err)
	dead := kvSlotOwner{proc: processIdentity{pid: self.proc.pid, startTime: self.proc.startTime + 1}, bootID: self.bootID}
	earlierBoot := kvSlotOwner{proc: self.proc, bootID: self.bootID + "-earlier"}

	pairs := consulApi.KVPairs{
		{Key: "node-a/3", Value: []byte(self.String()), ModifyIndex: 30},
		{Key: "node-a/5", Value: []byte(dead.String()), ModifyIndex: 50},
		{Key: "node-a/6", Value: []byte(earlierBoot.String()), ModifyIndex: 60},
		{Key: "node-a/7", ModifyIndex: 70},
		{Key: "node-a/9", Value: []byte("garbage"), ModifyIndex: 90},
		{Key: "node-a/x", Value: []byte(dead.String()), ModifyIndex: 100},
		{Key: "node-b/5", Value: []byte(dead.String()), ModifyIndex: 110},
	}

	orphaned, unowned := orphanedKVSlots(pairs, "node-a", self.bootID)

	assert.Equal(t, []orphanedKVSlot{{idx: 5, modifyIndex: 50}, {idx: 6, modifyIndex: 60}}, orphaned,
		"only slots whose owner process is gone or ran in an earlier boot are orphaned")
	assert.Equal(t, 2, unowned, "keys without a readable owner are counted and kept")
}

// TestStorageKVReclaimsOrphanedSlots needs a real Consul: it runs only with E2B_TEST_CONSUL=1 and the Consul address
// and CONSUL_TOKEN the orchestrator uses. It checks whether slot netns exist under /run/netns, so run it in a private
// mount namespace with tmpfs on /run/netns. The host network is never touched: the network teardown is replaced.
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
	for range 4 {
		slot, err := first.Acquire(ctx)
		require.NoError(t, err)
		pair, _, err := kv.Get(slot.Key, nil)
		require.NoError(t, err)
		require.NotNil(t, pair)
		assert.Equal(t, first.owner.String(), string(pair.Value), "a slot key names its holder from the start")
		slots = append(slots, slot)
	}

	// The first orchestrator "dies" without releasing: two of its keys now name a process that no longer exists and
	// one a process of an earlier boot; the last slot is still held by a live process.
	dead := kvSlotOwner{proc: processIdentity{pid: first.owner.proc.pid, startTime: first.owner.proc.startTime + 1}, bootID: first.owner.bootID}
	earlierBoot := kvSlotOwner{proc: first.owner.proc, bootID: first.owner.bootID + "-earlier"}
	for i, owner := range []kvSlotOwner{dead, dead, earlierBoot} {
		_, err := kv.Put(&consulApi.KVPair{Key: slots[i].Key, Value: []byte(owner.String())}, nil)
		require.NoError(t, err)
	}

	_, err = NewStorageKV(ctx, nodeID, Config{})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		keys, _, err := kv.Keys(nodeID+"/", "", nil)
		return err == nil && len(keys) == 1
	}, 10*time.Second, 100*time.Millisecond, "the three orphaned slot keys are deleted")

	keys, _, err := kv.Keys(nodeID+"/", "", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{slots[3].Key}, keys, "the slot of the live owner is kept")
	mu.Lock()
	assert.True(t, removed[slots[0].Idx] && removed[slots[1].Idx] && removed[slots[2].Idx] && !removed[slots[3].Idx])
	mu.Unlock()

	require.NoError(t, first.Release(slots[3]))
}
