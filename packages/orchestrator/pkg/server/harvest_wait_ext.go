package server

import "context"

// countHarvestWait counts the harvest of h in harvestSlotWaiting while it
// waits for its slot, for orchestrator.sandbox.start_slots.
func countHarvestWait(h *prefetchHarvester) {
	acquire := h.acquire
	h.acquire = func(ctx context.Context) error {
		harvestSlotWaiting.Add(1)
		defer harvestSlotWaiting.Add(-1)

		return acquire(ctx)
	}
}
