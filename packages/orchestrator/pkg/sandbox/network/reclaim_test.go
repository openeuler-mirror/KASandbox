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

// The host rules of all slots go in one batch, or per slot when the batch fails; a failed batch is no failure of its own.
func TestRemoveLeakedSlotsDeletesHostRulesOnceOrPerSlot(t *testing.T) {
	for _, batchErr := range []error{nil, errors.New("iptables-restore failed")} {
		var batches [][]int
		var mu sync.Mutex
		removed := map[int]bool{}
		reclaimed, failures := removeLeakedSlots(leakedTestSlots(t, 1, 2, 3),
			func(batch []*Slot) error {
				var idxs []int
				for _, s := range batch {
					idxs = append(idxs, s.Idx)
				}
				batches = append(batches, idxs)

				return batchErr
			},
			func(slot *Slot, deleteHostRules bool) error {
				mu.Lock()
				defer mu.Unlock()
				removed[slot.Idx] = deleteHostRules
				if slot.Idx == 2 {
					return errors.New("veth busy")
				}

				return nil
			})
		perSlot := batchErr != nil
		assert.Equal(t, [][]int{{1, 2, 3}}, batches)
		assert.Equal(t, map[int]bool{1: perSlot, 2: perSlot, 3: perSlot}, removed)
		assert.Equal(t, 2, reclaimed)
		require.Len(t, failures, 1)
		assert.ErrorContains(t, failures[0], "failed to remove network slot 2")
	}
}

func TestRemoveLeakedSlotsRunsInParallel(t *testing.T) {
	old := closeCleanupWorkers
	closeCleanupWorkers = 4
	t.Cleanup(func() { closeCleanupWorkers = old })
	slots := leakedTestSlots(t, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12)
	var running, peak atomic.Int32
	start := time.Now()
	reclaimed, failures := removeLeakedSlots(slots,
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
	assert.Equal(t, int32(4), peak.Load(), "at most closeCleanupWorkers slots at once, and that many")
	assert.Less(t, time.Since(start), 500*time.Millisecond, "12 slots of 50 ms on 4 workers take about 150 ms")
}
