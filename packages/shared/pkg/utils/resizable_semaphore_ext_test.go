package utils

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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
