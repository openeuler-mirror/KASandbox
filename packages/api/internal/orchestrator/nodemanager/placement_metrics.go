package nodemanager

import (
	"sync/atomic"

	"github.com/e2b-dev/infra/packages/shared/pkg/smap"
)

type SandboxResources struct {
	CPUs      int64
	MiBMemory int64
}

type PlacementMetrics struct {
	sandboxesInProgress *smap.Map[SandboxResources]
	// inProgressCPUs is the CPU sum of sandboxesInProgress, kept up to date under
	// the map's shard lock so placement scoring does not copy the whole map for
	// every candidate node.
	inProgressCPUs atomic.Int64

	createSuccess atomic.Uint64
	createFails   atomic.Uint64
}

func (p *PlacementMetrics) Success(sandboxID string) {
	p.createSuccess.Add(1)
	p.removeSandbox(sandboxID)
}

func (p *PlacementMetrics) Skip(sandboxID string) {
	p.removeSandbox(sandboxID)
}

func (p *PlacementMetrics) Fail(sandboxID string) {
	p.createFails.Add(1)
	p.removeSandbox(sandboxID)
}

func (p *PlacementMetrics) SuccessCount() uint64 {
	return p.createSuccess.Load()
}

func (p *PlacementMetrics) FailsCount() uint64 {
	return p.createFails.Load()
}

func (p *PlacementMetrics) InProgress() map[string]SandboxResources {
	return p.sandboxesInProgress.Items()
}

func (p *PlacementMetrics) InProgressCount() uint32 {
	return uint32(p.sandboxesInProgress.Count())
}

// InProgressCPUs returns the CPUs requested by the sandboxes being placed.
func (p *PlacementMetrics) InProgressCPUs() int64 {
	return p.inProgressCPUs.Load()
}

func (p *PlacementMetrics) StartPlacing(sandboxID string, resources SandboxResources) {
	p.sandboxesInProgress.Upsert(sandboxID, resources, func(exist bool, old, resources SandboxResources) SandboxResources {
		if exist {
			p.inProgressCPUs.Add(-old.CPUs)
		}
		p.inProgressCPUs.Add(resources.CPUs)

		return resources
	})
}

func (p *PlacementMetrics) removeSandbox(sandboxID string) {
	p.sandboxesInProgress.RemoveCb(sandboxID, func(_ string, resources SandboxResources, exists bool) bool {
		if exists {
			p.inProgressCPUs.Add(-resources.CPUs)
		}

		return exists
	})
}
