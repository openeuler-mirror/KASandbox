//go:build linux

package userfaultfd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrefaultReportsABusySandbox(t *testing.T) {
	t.Parallel()
	u := &Userfaultfd{}
	u.settleRequests.Lock()
	_, err := u.Prefault(t.Context(), 0, nil)
	require.ErrorIs(t, err, ErrPrefaultBusy)
	u.settleRequests.Unlock()
	u.closed = true
	_, err = u.Prefault(t.Context(), 0, nil)
	require.ErrorIs(t, err, ErrClosed)
	require.True(t, u.settleRequests.TryLock(), "the read lock is given back")
}
