//go:build linux

package nbd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func newWatch(handlers int) (*connWatch, *[]uint32) {
	w := &connWatch{}
	for range handlers {
		w.add()
	}
	fired := &[]uint32{}

	return w, fired
}

func record(fired *[]uint32) func(uint32) {
	return func(idx uint32) { *fired = append(*fired, idx) }
}

func TestConnWatchFiresWhenLastHandlerStops(t *testing.T) {
	t.Parallel()

	w, fired := newWatch(2)
	w.arm(7, record(fired))

	w.done(false)
	assert.Empty(t, *fired, "one connection is still served")

	w.done(false)
	assert.Equal(t, []uint32{7}, *fired)
}

func TestConnWatchFiresOnArmWhenAllStopped(t *testing.T) {
	t.Parallel()

	w, fired := newWatch(1)
	w.done(false)
	assert.Empty(t, *fired, "not armed yet")

	w.arm(3, record(fired))
	assert.Equal(t, []uint32{3}, *fired)
}

func TestConnWatchNotArmed(t *testing.T) {
	t.Parallel()

	w, fired := newWatch(1)
	w.done(false)
	assert.Empty(t, *fired)
}

func TestConnWatchDisarmed(t *testing.T) {
	t.Parallel()

	w, fired := newWatch(1)
	w.arm(5, record(fired))
	w.disarm()
	w.done(false)
	assert.Empty(t, *fired)
}

func TestConnWatchDeliberateStop(t *testing.T) {
	t.Parallel()

	w, fired := newWatch(2)
	w.arm(5, record(fired))
	w.done(true)
	w.done(false)
	assert.Empty(t, *fired, "a stop the mount asked for ends the watch")
}

func TestConnWatchFiresOnce(t *testing.T) {
	t.Parallel()

	w, fired := newWatch(1)
	w.arm(9, record(fired))
	w.done(false)
	w.arm(9, record(fired))
	assert.Equal(t, []uint32{9}, *fired)
}

func TestConnWatchNilDisarm(t *testing.T) {
	t.Parallel()

	var w *connWatch
	assert.NotPanics(t, w.disarm)
}
