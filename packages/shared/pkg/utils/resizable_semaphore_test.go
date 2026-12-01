package utils

import (
	"context"
	"errors"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// basic correctness
// -----------------------------------------------------------------------------

func TestBasicAcquireTryRelease(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	err = s.Acquire(t.Context(), 1)
	require.NoError(t, err)
	got := s.TryAcquire(1)
	require.True(t, got, "TryAcquire should have succeeded with remaining capacity")
	got = s.TryAcquire(1)
	require.False(t, got, "TryAcquire should have failed (limit exceeded)")
	s.Release(2) // returns everything
	got = s.TryAcquire(2)
	require.True(t, got, "TryAcquire should succeed after Release")
}

// -----------------------------------------------------------------------------
// Acquire with limit changes
// -----------------------------------------------------------------------------
func TestAcquireWithLimitIncrease(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	err = s.Acquire(t.Context(), 1)
	require.NoError(t, err)

	// Try to acquire 2, should block
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := s.Acquire(t.Context(), 2)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	}()

	time.Sleep(50 * time.Millisecond) // ensure goroutine is blocked

	// Increase limit to allow the second acquire
	s.SetLimit(3)

	select {
	case <-done:
	case <-time.After(50 * time.Millisecond):
		t.Fatal("Acquire did not unblock after SetLimit")
	}
}

func TestAcquireWithLimitDecrease(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(3)
	require.NoError(t, err)

	err = s.Acquire(t.Context(), 2)
	require.NoError(t, err)

	// Try to acquire 2 more, should block
	done := make(chan error)
	go func() {
		defer close(done)
		done <- s.Acquire(t.Context(), 2)
	}()

	time.Sleep(50 * time.Millisecond) // ensure goroutine is blocked

	// Decrease limit to below current usage
	err = s.SetLimit(2)
	require.NoError(t, err)

	select {
	case <-done:
		t.Fatal("Acquire should not have unblocked after SetLimit decrease")
	case <-time.After(50 * time.Millisecond):
	}

	s.Release(2)
	// Now it should succeed since we released enough
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(50 * time.Millisecond):
		t.Fatal("Acquire did not unblock after Release")
	}
}

// -----------------------------------------------------------------------------
// error handling
// -----------------------------------------------------------------------------
func TestAcquireErrorsOnNegativeN(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	err = s.Acquire(t.Context(), -1) // should fail
	if err == nil {
		t.Fatalf("expected error on negative n, got nil")
	}
}

func TestAcquireErrorsOnZeroN(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	err = s.Acquire(t.Context(), 0) // should fail
	if err == nil {
		t.Fatalf("expected error on zero n, got nil")
	}
}

func TestReleaseErrorsOnNegativeN(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	require.Panics(t, func() {
		s.Release(-1)
	})
}

func TestReleaseMoreThanAcquired(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	// should panic on negative release
	require.Panics(t, func() {
		s.Release(2)
	})
}

func TestReleaseErrorsOnZero(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	require.Panics(t, func() {
		s.Release(0)
	})
}

func TestSetLimitErrorsOnNegativeLimit(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	err = s.SetLimit(-1)
	assert.Error(t, err, "SetLimit should return an error for negative limit")
}

func TestSetLimitErrorsOnZeroLimit(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(2)
	require.NoError(t, err)

	err = s.SetLimit(0)
	assert.Error(t, err, "SetLimit should return an error for zero limit")
}

func TestNewAdjustableSemaphoreErrorsOnNegativeLimit(t *testing.T) {
	t.Parallel()
	_, err := NewAdjustableSemaphore(-1)
	assert.Error(t, err, "NewAdjustableSemaphore should return an error for negative limit")
}

func TestNewAdjustableSemaphoreErrorsOnZeroLimit(t *testing.T) {
	t.Parallel()
	_, err := NewAdjustableSemaphore(0)
	assert.Error(t, err, "NewAdjustableSemaphore should return an error for zero limit")
}

// -----------------------------------------------------------------------------
// blocking behaviour and SetLimit
// -----------------------------------------------------------------------------

func TestAcquireBlocksUntilRelease(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(1)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	if err := s.Acquire(ctx, 1); err != nil {
		t.Fatalf("initial acquire failed: %v", err)
	}

	done := make(chan struct{})
	go func() {
		// will block until Release below
		_ = s.Acquire(ctx, 1)
		close(done)
	}()

	// give goroutine time to park
	time.Sleep(20 * time.Millisecond)
	s.Release(1)

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("Acquire did not unblock after Release")
	}
}

func TestAcquireUnblocksOnSetLimit(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(1)
	require.NoError(t, err)
	if err := s.Acquire(t.Context(), 1); err != nil {
		t.Fatalf("initial acquire failed: %v", err)
	}

	done := make(chan struct{})
	go func() {
		_ = s.Acquire(t.Context(), 1) // waits
		close(done)
	}()

	time.Sleep(10 * time.Millisecond) // ensure waiter is parked
	s.SetLimit(2)                     // enlarges limit

	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("Acquire did not unblock after SetLimit")
	}
}

// -----------------------------------------------------------------------------
// context cancellation
// -----------------------------------------------------------------------------

func TestAcquireRespectsContextCancel(t *testing.T) {
	t.Parallel()
	s, err := NewAdjustableSemaphore(1)
	require.NoError(t, err)

	_ = s.Acquire(t.Context(), 1)

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error)
	go func() { errCh <- s.Acquire(ctx, 1) }()

	time.Sleep(10 * time.Millisecond) // let it block
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("Acquire didn’t return after context cancellation")
	}
}

type semaphoreCancelContext struct {
	context.Context //nolint:containedctx // Injects cancellation between Acquire's context check and Wait.

	cancel context.CancelFunc
}

func (c *semaphoreCancelContext) Err() error {
	err := c.Context.Err()
	if err == nil {
		c.cancel()
		runtime.Gosched()
	}

	return err
}

func TestAcquireCancellationBeforeWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		for range 100 {
			s, err := NewAdjustableSemaphore(1)
			require.NoError(t, err)
			require.True(t, s.TryAcquire(1))

			ctx, cancel := context.WithCancel(t.Context())
			cancelOnCheck := &semaphoreCancelContext{Context: ctx, cancel: cancel}
			result := make(chan error, 1)
			go func() { result <- s.Acquire(cancelOnCheck, 1) }()
			synctest.Wait()
			cancel()

			select {
			case err := <-result:
				require.ErrorIs(t, err, context.Canceled)
			default:
				s.mu.Lock()
				s.cond.Broadcast()
				s.mu.Unlock()
				synctest.Wait()
				<-result
				t.Fatal("Acquire missed cancellation before entering Wait")
			}
		}
	})
}

// -----------------------------------------------------------------------------
// race-detector stress
// -----------------------------------------------------------------------------

func TestConcurrentStressNoDeadlockOrRace(t *testing.T) {
	t.Parallel()
	const (
		gor        = 20
		iterations = 1_000
	)
	s, err := NewAdjustableSemaphore(5)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(gor)
	for range gor {
		go func() {
			defer wg.Done()
			for range iterations {
				_ = s.Acquire(t.Context(), 1)
				// tiny critical-section
				s.Release(1)
			}
		}()
	}
	wg.Wait()

	// yield to the scheduler to let any stale callbacks run
	runtime.Gosched()
}

func queued(s *AdjustableSemaphore) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.fifo.Len()
}

// startWaiter starts an Acquire of one unit and waits until it is queued.
func startWaiter(t *testing.T, s *AdjustableSemaphore, ctx context.Context, got chan<- int, id int) <-chan error {
	t.Helper()
	before := queued(s)
	done := make(chan error, 1)
	go func() {
		err := s.Acquire(ctx, 1)
		if err == nil {
			got <- id
		}
		done <- err
	}()
	require.Eventually(t, func() bool { return queued(s) == before+1 }, 2*time.Second, time.Millisecond)

	return done
}

func TestFIFOSemaphoreServesWaitersInOrder(t *testing.T) {
	t.Parallel()

	s, err := NewFIFOAdjustableSemaphore(1)
	require.NoError(t, err)
	require.NoError(t, s.Acquire(t.Context(), 1))

	got := make(chan int, 3)
	for id := range 3 {
		startWaiter(t, s, t.Context(), got, id)
	}
	require.False(t, s.TryAcquire(1), "no overtaking the queue")

	for want := range 3 {
		s.Release(1)
		require.Equal(t, want, <-got)
	}
	s.Release(1)
	used, limit := s.Stats()
	require.Zero(t, used)
	require.Equal(t, int64(1), limit)
}

func TestFIFOSemaphoreCancelledWaiterLeavesTheQueue(t *testing.T) {
	t.Parallel()

	s, err := NewFIFOAdjustableSemaphore(1)
	require.NoError(t, err)
	require.NoError(t, s.Acquire(t.Context(), 1))

	got := make(chan int, 2)
	ctx, cancel := context.WithCancel(t.Context())
	first := startWaiter(t, s, ctx, got, 0)
	startWaiter(t, s, t.Context(), got, 1)

	cancel()
	require.ErrorIs(t, <-first, context.Canceled)
	require.Equal(t, 1, queued(s))

	s.Release(1)
	require.Equal(t, 1, <-got, "the one behind the cancelled waiter is served")
	s.Release(1)

	// A done ctx is refused before queueing.
	require.NoError(t, s.Acquire(t.Context(), 1))
	done, cancelDone := context.WithCancel(t.Context())
	cancelDone()
	require.ErrorIs(t, s.Acquire(done, 1), context.Canceled)
	require.Zero(t, queued(s))
	s.Release(1)
}

func TestFIFOSemaphoreSetLimitServesTheQueue(t *testing.T) {
	t.Parallel()

	s, err := NewFIFOAdjustableSemaphore(1)
	require.NoError(t, err)
	require.NoError(t, s.Acquire(t.Context(), 1))

	got := make(chan int, 2)
	startWaiter(t, s, t.Context(), got, 0)
	startWaiter(t, s, t.Context(), got, 1)
	require.NoError(t, s.SetLimit(3))
	// Both are granted at once; which goroutine reports first is up to the scheduler.
	require.ElementsMatch(t, []int{0, 1}, []int{<-got, <-got})
	require.Zero(t, queued(s))
	used, _ := s.Stats()
	require.Equal(t, int64(3), used)
}

// Under load with cancellations every unit comes back.
func TestFIFOSemaphoreConservesUnits(t *testing.T) {
	t.Parallel()

	s, err := NewFIFOAdjustableSemaphore(4)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			for range 50 {
				ctx, cancel := context.WithTimeout(t.Context(), time.Duration(rand.IntN(200))*time.Microsecond)
				if s.Acquire(ctx, 1) == nil {
					s.Release(1)
				}
				cancel()
			}
		})
	}
	wg.Wait()

	used, _ := s.Stats()
	require.Zero(t, used)
	require.Zero(t, queued(s))
}

func TestPlainSemaphoreHasNoQueue(t *testing.T) {
	t.Parallel()

	s, err := NewAdjustableSemaphore(1)
	require.NoError(t, err)
	require.Nil(t, s.fifo)
	require.True(t, s.TryAcquire(1))
	s.Release(1)
}
