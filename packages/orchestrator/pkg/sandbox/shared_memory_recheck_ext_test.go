package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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
