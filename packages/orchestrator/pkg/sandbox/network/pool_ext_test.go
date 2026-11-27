//go:build linux

package network

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With pre-warming off (NETWORK_POOL_NEW_SLOTS_SIZE=0) Populate closes
// newSlots at once, and Get must build the slot itself instead of taking nil
// from the closed channel. fakeStorage fails Acquire, so nothing is created.
func TestGet_PrewarmingDisabledCreatesTheSlot(t *testing.T) {
	t.Parallel()

	pool := NewPool(0, 4, &fakeStorage{}, Config{IsolateNetNSDir: "false"})
	pool.Populate(t.Context())

	slot, err := pool.Get(t.Context(), nil, EgressClassSandbox)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "failed to acquire network slot")
	assert.Nil(t, slot)
}

// A Get racing the shutdown can see newSlots closed by Populate before it sees
// done; it must report the pool closed, not hand out a nil slot.
func TestGet_ClosedNewSlotsReturnsErrClosed(t *testing.T) {
	t.Parallel()

	pool := NewPool(2, 4, &fakeStorage{}, Config{IsolateNetNSDir: "false"})
	close(pool.newSlots)

	slot, err := pool.Get(t.Context(), nil, EgressClassSandbox)
	require.ErrorIs(t, err, ErrClosed)
	assert.Nil(t, slot)
}

func TestWaitQuietWakesWhenThePoolRunsLow(t *testing.T) {
	saved := poolQuiet
	poolQuiet = 3 * time.Second
	t.Cleanup(func() { poolQuiet = saved })

	// A small pool that is empty does not wait for the node to go quiet.
	small := &Pool{newSlots: make(chan *Slot, 3), done: make(chan struct{})}
	markSlotActivity()
	start := time.Now()
	require.True(t, small.waitQuiet(t.Context()))
	require.Less(t, time.Since(start), time.Second)

	p := &Pool{newSlots: make(chan *Slot, 8), done: make(chan struct{})}
	for range 4 {
		p.newSlots <- &Slot{}
	}
	markSlotActivity()

	returned := make(chan time.Duration, 1)
	start = time.Now()
	go func() {
		p.waitQuiet(t.Context())
		returned <- time.Since(start)
	}()

	time.Sleep(100 * time.Millisecond)
	select {
	case <-returned:
		t.Fatal("waitQuiet returned while the pool was still a quarter full and busy")
	default:
	}

	// A burst takes the pool below a quarter of its size.
	for range 3 {
		<-p.newSlots
	}
	select {
	case d := <-returned:
		require.Less(t, d, time.Second)
	case <-time.After(2 * time.Second):
		t.Fatal("waitQuiet kept sleeping after the pool ran low")
	}
}

// newDeniedTestPool is a pool with a deny-egress queue of the given size, as
// E2B_HARVEST_DENIED_SLOTS builds it. It leaves /run/netns alone.
func newDeniedTestPool(storage *fakeStorage, denied int) *Pool {
	pool := NewPool(2, 4, storage, Config{IsolateNetNSDir: "false"})
	pool.deniedSlots = make(chan *Slot, denied)

	return pool
}

// newDeniedTestSlot is a slot as a throwaway leaves it after DenyEgress.
func newDeniedTestSlot(idx int) *Slot {
	slot := newTestSlot(idx)
	slot.firewallCustomRules.Store(true)
	slot.egressDenied.Store(true)

	return slot
}

// recycle keeps a slot that still denies egress for the next throwaway: it
// goes to the deny-egress queue, not the reused pool, without a reset. A reset
// would fail here, as the slot has no netns, and clean the slot up.
func TestRecycle_QueuesADeniedSlotWithoutReset(t *testing.T) {
	t.Parallel()

	storage := &fakeStorage{}
	pool := newDeniedTestPool(storage, 1)
	slot := newDeniedTestSlot(1)

	require.NoError(t, pool.recycle(t.Context(), slot))
	require.Len(t, pool.deniedSlots, 1)
	assert.Same(t, slot, <-pool.deniedSlots)
	assert.Empty(t, pool.reusedSlots)
	assert.True(t, slot.firewallCustomRules.Load(), "a queued slot must still be reset if it goes to the reused pool")
	assert.Zero(t, storage.released.Load())
}

// A slot that does not deny egress is recycled into the reused pool as before.
func TestRecycle_KeepsOtherSlotsOutOfTheDeniedQueue(t *testing.T) {
	t.Parallel()

	pool := newDeniedTestPool(&fakeStorage{}, 1)
	slot := newTestSlot(1)

	require.NoError(t, pool.recycle(t.Context(), slot))
	assert.Empty(t, pool.deniedSlots)
	require.Len(t, pool.reusedSlots, 1)
	assert.Same(t, slot, <-pool.reusedSlots)
}

func TestTryQueueDenied(t *testing.T) {
	t.Parallel()

	t.Run("switch off", func(t *testing.T) {
		t.Parallel()

		pool := newDeniedTestPool(&fakeStorage{}, 1)
		pool.deniedSlots = nil

		queued, cause := pool.tryQueueDenied(t.Context(), newDeniedTestSlot(1))
		assert.False(t, queued)
		assert.NoError(t, cause)
	})

	t.Run("egress not denied", func(t *testing.T) {
		t.Parallel()

		pool := newDeniedTestPool(&fakeStorage{}, 1)

		queued, cause := pool.tryQueueDenied(t.Context(), newTestSlot(1))
		assert.False(t, queued)
		assert.NoError(t, cause)
		assert.Empty(t, pool.deniedSlots)
	})

	t.Run("queue full", func(t *testing.T) {
		t.Parallel()

		pool := newDeniedTestPool(&fakeStorage{}, 1)
		pool.deniedSlots <- newDeniedTestSlot(1)

		queued, cause := pool.tryQueueDenied(t.Context(), newDeniedTestSlot(2))
		assert.False(t, queued)
		assert.NoError(t, cause)
		assert.Len(t, pool.deniedSlots, 1)
	})

	t.Run("pool closed", func(t *testing.T) {
		t.Parallel()

		pool := newDeniedTestPool(&fakeStorage{}, 1)
		pool.closed = true

		queued, cause := pool.tryQueueDenied(t.Context(), newDeniedTestSlot(1))
		assert.False(t, queued)
		require.ErrorIs(t, cause, ErrClosed)
		assert.Empty(t, pool.deniedSlots)
	})
}

// GetDenied takes a queued deny-egress slot before any other, as it is.
func TestGetDenied_TakesTheQueuedSlotFirst(t *testing.T) {
	t.Parallel()

	pool := newDeniedTestPool(&fakeStorage{}, 1)
	denied, reused := newDeniedTestSlot(1), newTestSlot(2)
	pool.deniedSlots <- denied
	pool.reusedSlots <- reused

	got, err := pool.GetDenied(t.Context(), EgressClassSandbox)
	require.NoError(t, err)
	assert.Same(t, denied, got)
	assert.True(t, got.EgressDenied())
	assert.Len(t, pool.reusedSlots, 1)
}

// With the queue empty, GetDenied gets a slot like Get, and the caller has to
// deny egress on it.
func TestGetDenied_FallsBackToGet(t *testing.T) {
	t.Parallel()

	pool := newDeniedTestPool(&fakeStorage{}, 1)
	reused := newTestSlot(2)
	pool.reusedSlots <- reused

	got, err := pool.GetDenied(t.Context(), EgressClassSandbox)
	require.NoError(t, err)
	assert.Same(t, reused, got)
	assert.False(t, got.EgressDenied())
}

// Get never hands out a queued deny-egress slot.
func TestGet_SkipsTheDeniedQueue(t *testing.T) {
	t.Parallel()

	pool := newDeniedTestPool(&fakeStorage{}, 1)
	pool.deniedSlots <- newDeniedTestSlot(1)
	close(pool.newSlots)

	_, err := pool.Get(t.Context(), nil, EgressClassSandbox)
	require.ErrorIs(t, err, ErrClosed)
	assert.Len(t, pool.deniedSlots, 1)
}

// Close tears the queued deny-egress slots down with the other pooled slots.
func TestDrainDenied(t *testing.T) {
	t.Parallel()

	pool := newDeniedTestPool(&fakeStorage{}, 2)
	a, b := newDeniedTestSlot(1), newDeniedTestSlot(2)
	pool.deniedSlots <- a
	pool.deniedSlots <- b

	assert.ElementsMatch(t, []*Slot{a, b}, pool.drainDenied())
	assert.Empty(t, pool.deniedSlots)

	pool.deniedSlots = nil
	assert.Empty(t, pool.drainDenied())
}

func TestDeniedSlotsSize(t *testing.T) {
	// Not parallel: mutates process env.
	tests := []struct {
		env  string
		want int
	}{
		{env: "", want: defaultDeniedSlotsSize},
		{env: "32", want: 32},
		{env: "0", want: defaultDeniedSlotsSize},
		{env: "-1", want: defaultDeniedSlotsSize},
		{env: "x", want: defaultDeniedSlotsSize},
	}

	for _, tt := range tests {
		t.Setenv("E2B_HARVEST_MAX_CONCURRENT", tt.env)
		assert.Equal(t, tt.want, deniedSlotsSize(), "E2B_HARVEST_MAX_CONCURRENT=%q", tt.env)
	}
}
