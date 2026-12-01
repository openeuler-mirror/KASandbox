//go:build linux

package network

import (
	"context"
	"fmt"
	"sync"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// ReclaimLeakedSlots tears down network namespaces and slots left over from a
// previous orchestrator run. It discovers leaked slots by scanning netnsDir:
// the netns entry is a reliable record of every leaked slot, because it is
// created before any host-side networking in CreateNetwork and removed last in
// RemoveNetwork (which preserves it as a rediscovery anchor if host-side
// teardown fails). It returns the number of slots removed and any failures.
func ReclaimLeakedSlots(netnsDir string, config Config, egressProxy EgressProxy) (int, []error) {
	var failures []error

	slots, err := ListSlotNamespaces(netnsDir)
	if err != nil {
		failures = append(failures, err)
	}

	leaked := make([]*Slot, 0, len(slots))
	for _, idx := range slots {
		slot, err := NewSlot(fmt.Sprintf("startup-reclaim-%d", idx), idx, config, egressProxy)
		if err != nil {
			failures = append(failures, err)

			continue
		}

		leaked = append(leaked, slot)
	}

	reclaimed, removeFailures := removeLeakedSlots(leaked)

	return reclaimed, append(failures, removeFailures...)
}

// reclaimWorkers is how many leaked slots the startup reclaim tears down at
// once, as many as Pool.Close uses.
var reclaimWorkers = closeCleanupWorkers

// removeLeakedSlots tears down the slots a previous orchestrator run left
// behind the way Pool.Close tears down a pool: the host iptables rules of all
// of them with one iptables-restore per table, then the rest of each slot in
// parallel. One slot at a time, every host rule took its own iptables -D,
// each rewriting the whole table under the xtables lock: after a SIGKILL with
// 120 sandboxes, the 920 leaked slots kept the restarted orchestrator from
// serving for five minutes. If the batch fails, each slot deletes its own
// rules as before. A slot in an external netns keeps its own teardown.
func removeLeakedSlots(slots []*Slot) (int, []error) {
	return removeLeakedSlotsWith(slots, DeleteSlotsHostRules, func(slot *Slot, deleteHostRules bool) error {
		if slot.ExternalNetNS {
			return slot.RemoveNetwork()
		}

		return slot.removeNetwork(deleteHostRules)
	})
}

func removeLeakedSlotsWith(
	slots []*Slot,
	deleteRules func([]*Slot) error,
	remove func(slot *Slot, deleteHostRules bool) error,
) (int, []error) {
	if len(slots) == 0 {
		return 0, nil
	}

	own := make([]*Slot, 0, len(slots))
	for _, slot := range slots {
		if !slot.ExternalNetNS {
			own = append(own, slot)
		}
	}

	deleteHostRules := false
	if len(own) > 0 {
		if err := deleteRules(own); err != nil {
			deleteHostRules = true
			logger.L().Warn(context.Background(), "startup reclaim: batch delete of host iptables rules failed, deleting them per slot",
				zap.Int("slots", len(own)), zap.Error(err))
		}
	}

	var (
		mu        sync.Mutex
		wg        sync.WaitGroup
		reclaimed int
		failures  []error
	)

	queue := make(chan *Slot)
	for range max(reclaimWorkers, 1) {
		wg.Go(func() {
			for slot := range queue {
				err := remove(slot, deleteHostRules)

				mu.Lock()
				if err != nil {
					failures = append(failures, fmt.Errorf("failed to remove network slot %d: %w", slot.Idx, err))
				} else {
					reclaimed++
				}
				mu.Unlock()
			}
		})
	}

	for _, slot := range slots {
		queue <- slot
	}
	close(queue)
	wg.Wait()

	return reclaimed, failures
}
