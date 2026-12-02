//go:build linux

package userfaultfd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLockForPrefaultReportsABusySandbox(t *testing.T) {
	t.Parallel()
	u := &Userfaultfd{}
	u.settleRequests.Lock()
	_, err := u.lockForPrefault()
	require.ErrorIs(t, err, ErrPrefaultBusy)
	u.settleRequests.Unlock()
	unlock, err := u.lockForPrefault()
	require.NoError(t, err)
	unlock()
}
