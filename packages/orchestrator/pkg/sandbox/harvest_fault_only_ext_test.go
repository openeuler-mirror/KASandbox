//go:build linux

package sandbox

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func optionsOf(opts ...ResumeOption) *resumeOptions {
	var o resumeOptions
	for _, opt := range opts {
		opt(&o)
	}

	return &o
}

// Without E2B_HARVEST_FAULT_ONLY every resume copies its prefetch lists, the
// harvest's throwaway included.
//
//nolint:paralleltest // reads the package's harvestFaultOnly
func TestHarvestFaultOnlyOffByDefault(t *testing.T) {
	require.False(t, harvestFaultOnly)
	require.True(t, optionsOf().copiesPrefetchLists())
	require.True(t, optionsOf(ThrowawayResumeOptions()...).copiesPrefetchLists())
}

// With E2B_HARVEST_FAULT_ONLY only the harvest's throwaway, the resume kept out
// of the live registry, copies no prefetch list; a customer resume, a create
// and a network-isolated resume that goes live still do.
//
//nolint:paralleltest // replaces the package's harvestFaultOnly
func TestHarvestFaultOnlySkipsTheThrowawayOnly(t *testing.T) {
	old := harvestFaultOnly
	harvestFaultOnly = true
	t.Cleanup(func() { harvestFaultOnly = old })

	require.False(t, optionsOf(ThrowawayResumeOptions()...).copiesPrefetchLists())
	require.False(t, optionsOf(WithoutLiveRegistration()).copiesPrefetchLists())
	require.True(t, optionsOf().copiesPrefetchLists())
	require.True(t, optionsOf(WithDenyEgress()).copiesPrefetchLists())
	require.True(t, optionsOf(WithNodeMirrorIf(true)).copiesPrefetchLists())
}
