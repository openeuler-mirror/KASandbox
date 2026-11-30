//go:build linux

package network

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func leakedTestSlots(t *testing.T, idxs ...int) []*Slot {
	t.Helper()

	slots := make([]*Slot, 0, len(idxs))
	for _, idx := range idxs {
		slot, err := NewSlot("test", idx, Config{}, NewNoopEgressProxy())
		require.NoError(t, err)
		slots = append(slots, slot)
	}

	return slots
}

func TestRemoveLeakedSlotsDeletesHostRulesOnceThenSkipsThemPerSlot(t *testing.T) {
	slots := leakedTestSlots(t, 1, 2, 3, 4, 5)
	slots[4].ExternalNetNS = true

	var batches [][]int
	var mu sync.Mutex
	removed := map[int]bool{}

	reclaimed, failures := removeLeakedSlotsWith(slots,
		func(batch []*Slot) error {
			var idxs []int
			for _, s := range batch {
				idxs = append(idxs, s.Idx)
			}
			batches = append(batches, idxs)

			return nil
		},
		func(slot *Slot, deleteHostRules bool) error {
			mu.Lock()
			defer mu.Unlock()
			removed[slot.Idx] = deleteHostRules

			return nil
		})

	assert.Equal(t, 5, reclaimed)
	assert.Empty(t, failures)
	assert.Equal(t, [][]int{{1, 2, 3, 4}}, batches, "one batch, the slot in an external netns left out")
	assert.Equal(t, map[int]bool{1: false, 2: false, 3: false, 4: false, 5: false}, removed)
}

func TestRemoveLeakedSlotsFallsBackToPerSlotRulesWhenTheBatchFails(t *testing.T) {
	slots := leakedTestSlots(t, 1, 2, 3)

	var mu sync.Mutex
	removed := map[int]bool{}

	reclaimed, failures := removeLeakedSlotsWith(slots,
		func([]*Slot) error { return errors.New("iptables-restore failed") },
		func(slot *Slot, deleteHostRules bool) error {
			mu.Lock()
			defer mu.Unlock()
			removed[slot.Idx] = deleteHostRules
			if slot.Idx == 2 {
				return errors.New("veth busy")
			}

			return nil
		})

	assert.Equal(t, 2, reclaimed)
	require.Len(t, failures, 1, "the failed batch is not a failure of its own")
	assert.ErrorContains(t, failures[0], "failed to remove network slot 2")
	assert.Equal(t, map[int]bool{1: true, 2: true, 3: true}, removed)
}

func TestRemoveLeakedSlotsRunsInParallel(t *testing.T) {
	old := reclaimWorkers
	reclaimWorkers = 4
	t.Cleanup(func() { reclaimWorkers = old })

	slots := leakedTestSlots(t, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12)

	var running, peak atomic.Int32
	start := time.Now()
	reclaimed, failures := removeLeakedSlotsWith(slots,
		func([]*Slot) error { return nil },
		func(*Slot, bool) error {
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			running.Add(-1)

			return nil
		})

	assert.Equal(t, 12, reclaimed)
	assert.Empty(t, failures)
	assert.Equal(t, int32(4), peak.Load(), "at most reclaimWorkers slots at once, and that many")
	assert.Less(t, time.Since(start), 500*time.Millisecond, "12 slots of 50 ms on 4 workers take about 150 ms")
}

func TestRemoveLeakedSlotsWithNoSlotsDoesNothing(t *testing.T) {
	called := false
	reclaimed, failures := removeLeakedSlotsWith(nil,
		func([]*Slot) error { called = true; return nil },
		func(*Slot, bool) error { called = true; return nil })

	assert.Zero(t, reclaimed)
	assert.Empty(t, failures)
	assert.False(t, called)
}
