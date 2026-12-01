//go:build linux

package nbd

import (
	"testing"

	"github.com/mdlayher/genetlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func withConnPool(t *testing.T, on bool) {
	t.Helper()

	old := connectConnPool
	connectConnPool = on
	t.Cleanup(func() {
		connectConnPool = old
		genlPool.mu.Lock()
		idle := genlPool.idle
		genlPool.idle = nil
		genlPool.mu.Unlock()
		for _, c := range idle {
			c.Close()
		}
	})
}

func idleConns() int {
	genlPool.mu.Lock()
	defer genlPool.mu.Unlock()

	return len(genlPool.idle)
}

func TestGenlConnPoolOffCloses(t *testing.T) {
	withConnPool(t, false)

	c, err := getGenlConn()
	require.NoError(t, err)
	putGenlConn(c, true)
	assert.Equal(t, 0, idleConns())
}

func TestGenlConnPoolReuses(t *testing.T) {
	withConnPool(t, true)

	c, err := getGenlConn()
	require.NoError(t, err)
	putGenlConn(c, true)
	require.Equal(t, 1, idleConns())

	again, err := getGenlConn()
	require.NoError(t, err)
	assert.Same(t, c, again)
	assert.Equal(t, 0, idleConns())

	// The reused connection still works.
	_, err = again.GetFamily("nlctrl")
	require.NoError(t, err)
	putGenlConn(again, true)
}

func TestGenlConnPoolDropsUnclean(t *testing.T) {
	withConnPool(t, true)

	c, err := getGenlConn()
	require.NoError(t, err)
	putGenlConn(c, false)
	assert.Equal(t, 0, idleConns())
}

func TestGenlConnPoolBounded(t *testing.T) {
	withConnPool(t, true)

	conns := make([]*genetlink.Conn, 0, genlPoolMax+2)
	for range genlPoolMax + 2 {
		c, err := genetlink.Dial(nil)
		require.NoError(t, err)
		conns = append(conns, c)
	}
	for _, c := range conns {
		putGenlConn(c, true)
	}
	assert.Equal(t, genlPoolMax, idleConns())
}
