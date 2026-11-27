package nodemanager

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/e2b-dev/infra/packages/shared/pkg/smap"
)

func TestPlacementMetricsInProgressCPUs(t *testing.T) {
	t.Parallel()

	p := &PlacementMetrics{sandboxesInProgress: smap.New[SandboxResources]()}

	p.StartPlacing("a", SandboxResources{CPUs: 2})
	p.StartPlacing("b", SandboxResources{CPUs: 4})
	assert.Equal(t, int64(6), p.InProgressCPUs())

	// Placing the same sandbox again replaces its request.
	p.StartPlacing("a", SandboxResources{CPUs: 8})
	assert.Equal(t, int64(12), p.InProgressCPUs())

	p.Success("a")
	assert.Equal(t, int64(4), p.InProgressCPUs())

	// Removing a sandbox that is not being placed changes nothing.
	p.Fail("a")
	p.Skip("missing")
	assert.Equal(t, int64(4), p.InProgressCPUs())

	p.Fail("b")
	assert.Equal(t, int64(0), p.InProgressCPUs())
	assert.Equal(t, uint32(0), p.InProgressCount())
}
