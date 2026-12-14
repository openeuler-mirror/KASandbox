package vmm

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type testRestoreGate struct {
	left int
}

func (g *testRestoreGate) Leave() { g.left++ }

func TestRestoreGateContext(t *testing.T) {
	t.Parallel()

	require.Nil(t, RestoreGateFrom(context.Background()))

	gate := &testRestoreGate{}
	ctx := WithRestoreGate(context.Background(), gate)
	got := RestoreGateFrom(ctx)
	require.Same(t, gate, got)
	got.Leave()
	require.Equal(t, 1, gate.left)
}
