//go:build linux

package fc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// countingGate counts the enters and leaves of a restore gate.
type countingGate struct {
	enters, leaves int
}

func (g *countingGate) Enter(context.Context) error {
	g.enters++

	return nil
}

func (g *countingGate) Leave() { g.leaves++ }

// A resume without a gate enters nothing; with one, the function it returns
// leaves that gate.
func TestEnterRestoreGate(t *testing.T) {
	t.Parallel()

	p := &Process{}
	leave, err := p.enterRestoreGate(context.Background())
	require.NoError(t, err)
	leave()

	g := &countingGate{}
	leave, err = p.enterRestoreGate(WithRestoreGate(context.Background(), g))
	require.NoError(t, err)
	require.Equal(t, 1, g.enters)
	require.Zero(t, g.leaves)
	leave()
	require.Equal(t, 1, g.leaves)
}

// endResume leaves the gate once the resume ended, except for a start that
// failed by itself (StartExitError): the start may be retried, and its Enter
// must find the slot still held.
func TestEndResumeLeavesTheGateUnlessTheStartIsRetried(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		err       error
		vmRunning bool
		leaves    int
	}{
		{"resumed", nil, true, 1},
		{"failed after the VM ran", errors.New("envd did not answer"), true, 1},
		{"failed before the VM ran", errors.New("snapshot load refused"), false, 1},
		{"Firecracker exited by itself", fmt.Errorf("start: %w", &StartExitError{Output: "API thread spawn failed"}), false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := &countingGate{}
			err := (&Process{}).endResume(tc.err, tc.vmRunning, g.Leave)
			require.Equal(t, tc.leaves, g.leaves)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}
