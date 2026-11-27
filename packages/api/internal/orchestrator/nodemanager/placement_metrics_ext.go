package nodemanager

// InProgressCPUs returns the CPUs requested by the sandboxes being placed.
func (p *PlacementMetrics) InProgressCPUs() int64 {
	return p.inProgressCPUs.Load()
}
