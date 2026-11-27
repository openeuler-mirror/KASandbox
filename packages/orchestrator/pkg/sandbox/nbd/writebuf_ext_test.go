//go:build linux

package nbd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func withWriteBufPool(t *testing.T, on bool) {
	t.Helper()

	old := writeBufPool
	writeBufPool = on
	t.Cleanup(func() {
		writeBufPool = old
		for _, c := range writeBufFree {
			for len(c) > 0 {
				<-c
			}
		}
	})
}

func TestWriteBufClass(t *testing.T) {
	assert.Equal(t, 0, writeBufClass(1))
	assert.Equal(t, 0, writeBufClass(4096))
	assert.Equal(t, 1, writeBufClass(4097))
	assert.Equal(t, 5, writeBufClass(128<<10))
	assert.Equal(t, writeBufMaxShift-writeBufMinShift, writeBufClass(1<<20))
}

func TestWriteBufPoolReuses(t *testing.T) {
	withWriteBufPool(t, true)

	b := getWriteBuf(100 << 10)
	require.Len(t, b, 100<<10)
	assert.Equal(t, 128<<10, cap(b))
	first := &b[:1][0]
	putWriteBuf(b)

	c := getWriteBuf(65<<10 + 1)
	require.Len(t, c, 65<<10+1)
	assert.Same(t, first, &c[:1][0])
}

func TestWriteBufPoolOffAllocates(t *testing.T) {
	withWriteBufPool(t, false)

	b := getWriteBuf(100 << 10)
	assert.Len(t, b, 100<<10)
	assert.Equal(t, 100<<10, cap(b))
	putWriteBuf(b)
	for _, c := range writeBufFree {
		assert.Empty(t, c)
	}
}

func TestWriteBufPoolSkipsLargeAndForeign(t *testing.T) {
	withWriteBufPool(t, true)

	big := getWriteBuf(2 << 20)
	assert.Equal(t, 2<<20, cap(big))
	putWriteBuf(big)

	putWriteBuf(make([]byte, 100<<10)) // not a class size
	for _, c := range writeBufFree {
		assert.Empty(t, c)
	}
}

func TestWriteBufPoolBoundsIdle(t *testing.T) {
	withWriteBufPool(t, true)

	c := writeBufClass(1 << 20)
	n := cap(writeBufFree[c])
	bufs := make([][]byte, n+3)
	for i := range bufs {
		bufs[i] = getWriteBuf(1 << 20)
	}
	for _, b := range bufs {
		putWriteBuf(b)
	}
	assert.Len(t, writeBufFree[c], n)
}
