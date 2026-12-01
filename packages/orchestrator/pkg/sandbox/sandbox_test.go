//go:build linux

package sandbox

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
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
	require.True(t, optionsOf(WithNodeMirror()).copiesPrefetchLists())
}

func TestResumeMemoryMode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		memfd, wantMinor, minor bool
		privateBecause          string
		mode, reason            string
	}{
		{true, true, true, "flags", "memfd-minor", ""},
		{true, true, false, "flags", "memfd-copy", "minor-busy"},
		{true, false, false, "flags", "memfd-copy", "flags"},
		{false, false, false, "flags", "private", "flags"},
		{false, true, false, "firecracker", "private", "firecracker"},
	} {
		mode, reason := resumeMemoryMode(tc.memfd, tc.wantMinor, tc.minor, tc.privateBecause)
		assert.Equal(t, tc.mode, mode, "%+v", tc)
		assert.Equal(t, tc.reason, reason, "%+v", tc)
	}
}

// The Firecracker process is the one with start files to release.
var _ interface{ ReleaseStartFiles() } = (*fc.Process)(nil)

type startFilesProcess struct{ released int }

func (p *startFilesProcess) ReleaseStartFiles() { p.released++ }

func TestReleaseStartFiles(t *testing.T) {
	t.Parallel()

	p := &startFilesProcess{}
	releaseStartFiles(p)
	require.Equal(t, 1, p.released)

	// A process without start files: nothing to do.
	releaseStartFiles(struct{}{})
}
