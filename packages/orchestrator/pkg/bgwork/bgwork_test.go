package bgwork

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTrack(t *testing.T) {
	t.Parallel()

	before := Inflight()
	done := Track("test_kind")
	other := Track(NBDTeardown)
	require.Equal(t, before+2, Inflight())
	require.Equal(t, int64(1), counter("test_kind").Load())

	done()
	done()
	require.Equal(t, before+1, Inflight(), "counted once")
	require.Zero(t, counter("test_kind").Load())
	other()
	require.Equal(t, before, Inflight())
}
