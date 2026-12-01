//go:build linux

package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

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

// The kernel check a node passed at start runs again before resumes, at most
// every sharedGuestMemoryRecheck: a live patch disabled meanwhile keeps the
// later resumes private, and enabled again gives them the memfd back.
//
//nolint:paralleltest // replaces the package's shared guest memory check
func TestSharedGuestMemoryIsCheckedAgain(t *testing.T) {
	c := &sharedGuestMemoryCheck
	t.Cleanup(func() {
		c.check.Store(nil)
		c.at, c.err = time.Time{}, nil
	})
	expire := func() { c.at = time.Now().Add(-2 * sharedGuestMemoryRecheck) }

	require.NoError(t, sharedGuestMemoryRecheckErr(context.Background()), "nothing registered")

	calls := 0
	var result error
	SetSharedGuestMemoryCheck(func() error { calls++; return result }, nil)

	require.NoError(t, sharedGuestMemoryRecheckErr(context.Background()))
	require.NoError(t, sharedGuestMemoryRecheckErr(context.Background()))
	require.Zero(t, calls, "within the interval the answer at start stands")

	result = errors.New("live patch is not enabled")
	expire()
	require.Error(t, sharedGuestMemoryRecheckErr(context.Background()))
	require.Equal(t, 1, calls)

	result = nil
	expire()
	require.NoError(t, sharedGuestMemoryRecheckErr(context.Background()))
	require.Equal(t, 2, calls)
}

// A node that failed the check at start runs it again as well: a live patch
// enabled after the start gives the later resumes the memfd without a
// restart.
//
//nolint:paralleltest // replaces the package's shared guest memory check
func TestSharedGuestMemoryFailedAtStartIsCheckedAgain(t *testing.T) {
	c := &sharedGuestMemoryCheck
	t.Cleanup(func() {
		c.check.Store(nil)
		c.at, c.err = time.Time{}, nil
	})

	calls := 0
	result := errors.New("live patch is not enabled")
	SetSharedGuestMemoryCheck(func() error { calls++; return result }, result)

	require.Error(t, sharedGuestMemoryRecheckErr(context.Background()), "the answer at start stands")
	require.Zero(t, calls)

	result = nil
	c.at = time.Now().Add(-2 * sharedGuestMemoryRecheck)
	require.NoError(t, sharedGuestMemoryRecheckErr(context.Background()), "the patch was enabled meanwhile")
	require.Equal(t, 1, calls)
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
		{false, false, false, "kernel", "private", "kernel"},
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
