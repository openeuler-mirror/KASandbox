package block

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemAvailableIn(t *testing.T) {
	t.Parallel()

	got, err := memAvailableIn("MemTotal:       1000 kB\nMemFree:  10 kB\nMemAvailable:     2048 kB\n")
	require.NoError(t, err)
	assert.Equal(t, int64(2048<<10), got)

	_, err = memAvailableIn("MemTotal: 1000 kB\n")
	require.Error(t, err)
	_, err = memAvailableIn("MemAvailable: lots kB\n")
	require.Error(t, err)
}

// A mirror is released once MemAvailable falls below its size, and no new one
// is built for a while.
//
//nolint:paralleltest // replaces the process-wide mirror and its hooks
func TestMirrorReleasedUnderMemoryPressure(t *testing.T) {
	savedState, savedRetry := mirrorState.Load(), mirrorRetryAt.Load()
	savedAvail, savedRetire := memAvailable, retireMirrorLater
	t.Cleanup(func() {
		mirrorState.Store(savedState)
		mirrorRetryAt.Store(savedRetry)
		memAvailable, retireMirrorLater = savedAvail, savedRetire
	})

	const size = 1 << 20
	mir := &deviceMirror{buildID: "pressure", size: size, bufs: [][]byte{make([]byte, 1), nil, make([]byte, 1)}}
	mirrorState.Store(mir)
	var retired []*deviceMirror
	retireMirrorLater = func(m *deviceMirror) { retired = append(retired, m) }

	var avail int64 = 2 * size
	memAvailable = func() (int64, error) { return avail, nil }
	require.False(t, releaseMirrorUnderPressure(mir), "two copies, as much available")
	require.Same(t, mir, mirrorState.Load())

	avail = 2*size - 1
	require.True(t, releaseMirrorUnderPressure(mir))
	require.Nil(t, mirrorState.Load())
	require.Equal(t, []*deviceMirror{mir}, retired)
	require.Greater(t, mirrorRetryAt.Load(), mirrorNow(), "no mirror for a while")

	require.False(t, releaseMirrorUnderPressure(mir), "released once")
	require.Len(t, retired, 1)
}
