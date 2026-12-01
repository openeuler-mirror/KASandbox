//go:build linux

package network

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
)

type fakeStorage struct {
	released  atomic.Int64
	releaseFn func(*Slot) error
}

func (f *fakeStorage) Acquire(_ context.Context) (*Slot, error) {
	return nil, context.Canceled
}

func (f *fakeStorage) Release(s *Slot) error {
	f.released.Add(1)
	if f.releaseFn != nil {
		return f.releaseFn(s)
	}

	return nil
}

// testSlotIdxOffset keeps test slot indices outside the range any real
// pool would allocate (vrtSlotsSize == 32766) so cleanup()'s namespace
// teardown can't collide with namespaces another test binary is actively
// using — e.g. the smoketest package creating ns-2, ns-3, …
const testSlotIdxOffset = 1 << 30

func newTestSlot(idx int) *Slot {
	return &Slot{Idx: idx + testSlotIdxOffset, egressProxy: NoopEgressProxy{}}
}

// noopRelease satisfies returnSlot's ReleaseNotify parameter without doing
// anything. Tests cover the cleanup path and don't care about the
// network-release notification.
func noopRelease(context.Context, string) {}

// TestReturn_NoPanicDuringClose races Return against Close to guard
// against regressions of the send-on-closed-channel panic.
func TestReturn_NoPanicDuringClose(t *testing.T) {
	t.Parallel()

	const runs = 20
	const workers = 32
	const iters = 50

	for run := range runs {
		storage := &fakeStorage{}
		pool := NewPool(2, workers*iters, storage, Config{})
		close(pool.newSlots)

		var wg sync.WaitGroup
		start := make(chan struct{})

		for w := range workers {
			wg.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("Return panicked (run=%d worker=%d): %v", run, w, r)
					}
				}()

				<-start

				for i := range iters {
					_ = pool.returnSlot(t.Context(), newTestSlot(w*iters+i+1), noopRelease, 0)
				}
			})
		}

		close(start)
		_ = pool.Close(t.Context())

		wg.Wait()
	}
}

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

func TestClose_Idempotent(t *testing.T) {
	t.Parallel()

	pool := NewPool(2, 4, &fakeStorage{}, Config{})
	close(pool.newSlots)

	require.NoError(t, pool.Close(t.Context()))
	require.NoError(t, pool.Close(t.Context()))
}

// TestClose_CleansUpEverySlot: the parallel Close tears down every pooled
// slot, new and reused, exactly once.
func TestClose_CleansUpEverySlot(t *testing.T) {
	t.Parallel()

	newSlots, reusedSlots := 5, 3*closeCleanupWorkers
	storage := &fakeStorage{}
	pool := NewPool(newSlots+1, reusedSlots, storage, Config{})
	for i := range newSlots {
		pool.newSlots <- newTestSlot(100 + i)
	}
	close(pool.newSlots)
	for i := range reusedSlots {
		pool.reusedSlots <- newTestSlot(200 + i)
	}

	_ = pool.Close(t.Context())

	assert.Equal(t, int64(newSlots+reusedSlots), storage.released.Load())
	assert.Empty(t, pool.reusedSlots)
}

// TestReserveWarmSlot_KeepsConfiguredNewSlots: the new slots in the channel
// plus those the Populate workers are creating never exceed the configured
// size, however many workers run.
func TestReserveWarmSlot_KeepsConfiguredNewSlots(t *testing.T) {
	t.Parallel()

	pool := NewPool(3, 0, &fakeStorage{}, Config{})
	for i := range 3 {
		require.True(t, pool.reserveWarmSlot(), "reservation %d", i)
	}
	require.False(t, pool.reserveWarmSlot(), "a fourth slot was allowed")

	// One worker hands its slot over: still three in the pool.
	pool.newSlots <- newTestSlot(1)
	pool.releaseWarmSlot()
	require.False(t, pool.reserveWarmSlot(), "a slot in the channel was not counted")

	// Get takes it: room for one more.
	<-pool.newSlots
	require.True(t, pool.reserveWarmSlot())
	require.False(t, pool.reserveWarmSlot())
}

func TestReturn_AfterCloseCleansUpLocally(t *testing.T) {
	t.Parallel()

	storage := &fakeStorage{}
	pool := NewPool(2, 4, storage, Config{})
	close(pool.newSlots)

	require.NoError(t, pool.Close(t.Context()))

	before := storage.released.Load()
	err := pool.returnSlot(t.Context(), newTestSlot(1), noopRelease, 0)
	after := storage.released.Load()

	assert.Equal(t, int64(1), after-before, "Return after Close must invoke Storage.Release via cleanup")
	require.ErrorIs(t, err, ErrClosed)
}

func TestReturnAsync_DoesNotBlockOnReturnDelay(t *testing.T) {
	t.Parallel()

	storage := &fakeStorage{}
	pool := NewPool(2, 4, storage, Config{})
	close(pool.newSlots)

	done := make(chan struct{})
	go func() {
		defer close(done)

		_ = pool.ReturnAsync(t.Context(), newTestSlot(1), noopRelease, time.Hour)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ReturnAsync blocked on the return delay")
	}

	// Close short-circuits the hour-long delay into the cleanup path and
	// must not return before the slot is released.
	require.NoError(t, pool.Close(t.Context()))
	assert.Equal(t, int64(1), storage.released.Load(), "Close returned before the in-flight return released the slot")
}

// Every slot handed to ReturnAsync must be released by the time Close
// returns, whether cleaned up in flight or drained from reusedSlots.
func TestClose_WaitsForInFlightAsyncReturns(t *testing.T) {
	t.Parallel()

	const slots = 8

	storage := &fakeStorage{}
	pool := NewPool(2, slots, storage, Config{})
	close(pool.newSlots)

	for i := range slots {
		require.NoError(t, pool.ReturnAsync(t.Context(), newTestSlot(i+1), noopRelease, 10*time.Millisecond))
	}

	// Close error ignored: cleanup()'s netlink/iptables teardown may fail
	// in the test environment; the release count is the leak signal.
	_ = pool.Close(t.Context())

	assert.Equal(t, int64(slots), storage.released.Load(), "Close returned before all in-flight returns released their slots")
}

// After Close, ReturnAsync cannot register with Close's wait, so it must
// clean the slot up inline before returning.
func TestReturnAsync_AfterCloseCleansUpSynchronously(t *testing.T) {
	t.Parallel()

	storage := &fakeStorage{}
	pool := NewPool(2, 4, storage, Config{})
	close(pool.newSlots)

	require.NoError(t, pool.Close(t.Context()))

	err := pool.ReturnAsync(t.Context(), newTestSlot(1), noopRelease, time.Hour)
	require.ErrorIs(t, err, ErrClosed)
	assert.Equal(t, int64(1), storage.released.Load(), "ReturnAsync after Close must release the slot before returning")
}

func TestReturn_AfterClose_CleanupFailure_PreservesErrClosed(t *testing.T) {
	t.Parallel()

	boom := errors.New("boom")
	storage := &fakeStorage{releaseFn: func(_ *Slot) error { return boom }}
	pool := NewPool(2, 4, storage, Config{})
	close(pool.newSlots)

	require.NoError(t, pool.Close(t.Context()))

	err := pool.returnSlot(t.Context(), newTestSlot(1), noopRelease, 0)
	require.ErrorIs(t, err, ErrClosed)
	require.ErrorIs(t, err, boom)
}

func TestParseConfigIsolateNetNSDirDefault(t *testing.T) {
	// Not parallel: mutates process env.
	cfg, err := ParseConfig()
	require.NoError(t, err)
	// Default auto: shouldIsolateNetNSDir decides by the environment.
	// 默认 false：裸机与 k8s Pod 内都不隔离 /run/netns。
	assert.Equal(t, "false", cfg.IsolateNetNSDir)
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	assert.False(t, cfg.shouldIsolateNetNSDir())
}

func TestShouldIsolateNetNSDir(t *testing.T) {
	// Not parallel: mutates process env (KUBERNETES_SERVICE_HOST).
	tests := []struct {
		name  string
		mode  string
		inPod bool
		want  bool
	}{
		{name: "auto on bare metal isolates", mode: "auto", inPod: false, want: true},
		{name: "auto in k8s pod skips", mode: "auto", inPod: true, want: false},
		{name: "explicit true isolates even in pod", mode: "true", inPod: true, want: true},
		{name: "explicit false skips even on bare metal", mode: "false", inPod: false, want: false},
		{name: "unknown value treated as auto", mode: "", inPod: true, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.inPod {
				t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
			} else {
				t.Setenv("KUBERNETES_SERVICE_HOST", "")
			}

			cfg := Config{IsolateNetNSDir: tt.mode}
			assert.Equal(t, tt.want, cfg.shouldIsolateNetNSDir())
		})
	}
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

// Slots that go round the pool under load, through Get, GetDenied and
// Return, while the pool closes, are each released to the storage exactly
// once: none is lost, none is released twice. The slots are test slots
// without a namespace, recycled without a reset; the namespace work is for
// the root tests on a host.
func TestPoolConservesSlotsUnderLoad(t *testing.T) {
	t.Parallel()

	const total = 48
	var mu sync.Mutex
	releases := map[int]int{}
	storage := &fakeStorage{releaseFn: func(s *Slot) error {
		mu.Lock()
		releases[s.Idx]++
		mu.Unlock()

		return nil
	}}

	pool := NewPool(1, total, storage, Config{IsolateNetNSDir: "false"})
	pool.deniedSlots = make(chan *Slot, 8)
	close(pool.newSlots) // as Populate leaves it; every slot comes from the reused pool
	for i := range total {
		pool.reusedSlots <- newTestSlot(i)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 24 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(w), 11))
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
				get := pool.Get
				if r.IntN(4) == 0 {
					get = func(ctx context.Context, _ *orchestrator.SandboxNetworkConfig, class EgressClass) (*Slot, error) {
						return pool.GetDenied(ctx, class)
					}
				}
				slot, err := get(ctx, nil, EgressClassSandbox)
				cancel()
				if err != nil {
					continue
				}
				time.Sleep(time.Duration(r.IntN(200)) * time.Microsecond)
				_ = pool.returnSlot(context.Background(), slot, noopRelease, 0)
			}
		})
	}

	time.Sleep(200 * time.Millisecond)
	_ = pool.Close(t.Context()) // without root the namespace cleanup of a test slot fails; the slot is still released
	close(stop)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, releases, total, "every slot is released")
	for idx, n := range releases {
		require.Equal(t, 1, n, "slot %d released once", idx)
	}
	require.Empty(t, pool.reusedSlots)
	require.Empty(t, pool.deniedSlots)
}
