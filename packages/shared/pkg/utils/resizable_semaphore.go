package utils

import (
	"container/list"
	"context"
	"fmt"
	"sync"
)

type Semaphore interface {
	Acquire(ctx context.Context, n int64) error
	TryAcquire(n int64) bool
	Release(n int64)
}

type AdjustableSemaphore struct {
	mu   sync.Mutex
	cond *sync.Cond

	used  int64
	limit int64

	fifo *fifoWaiters // set by NewFIFOAdjustableSemaphore
}

// fifoWaiters is the queue of a semaphore made by NewFIFOAdjustableSemaphore.
type fifoWaiters struct {
	list.List
}

type fifoWaiter struct {
	n     int64
	ready chan struct{}
}

func NewAdjustableSemaphore(limit int64) (*AdjustableSemaphore, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("NewAdjustableSemaphore: limit must be > 0, got: %d", limit)
	}

	as := &AdjustableSemaphore{limit: limit}
	as.cond = sync.NewCond(&as.mu)

	return as, nil
}

// NewFIFOAdjustableSemaphore is NewAdjustableSemaphore for a semaphore that
// hands its units out in the order they were asked for: an Acquire that has to
// wait is served before any later one, and TryAcquire fails while one waits.
// The other semaphore wakes every waiter on each release and lets them race,
// so under a steady queue a request could lose again and again until its
// timeout while later ones went through.
func NewFIFOAdjustableSemaphore(limit int64) (*AdjustableSemaphore, error) {
	s, err := NewAdjustableSemaphore(limit)
	if err != nil {
		return nil, err
	}
	s.fifo = &fifoWaiters{}

	return s, nil
}

func (s *AdjustableSemaphore) Acquire(ctx context.Context, n int64) error {
	if s.fifo != nil {
		if n <= 0 {
			return fmt.Errorf("acquiring less than or equal to 0 elements is not supported, got: %d", n)
		}

		s.mu.Lock()
		if s.fifo.Len() == 0 && s.used+n <= s.limit {
			s.used += n
			s.mu.Unlock()

			return nil
		}
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()

			return err
		}
		w := &fifoWaiter{n: n, ready: make(chan struct{})}
		e := s.fifo.PushBack(w)
		s.mu.Unlock()

		select {
		case <-w.ready:
			return nil
		case <-ctx.Done():
			s.mu.Lock()
			defer s.mu.Unlock()
			select {
			case <-w.ready:
				// Granted just as ctx ended: give the units back.
				s.used -= n
			default:
				s.fifo.Remove(e)
			}
			s.grantLocked()

			return ctx.Err()
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if n <= 0 {
		return fmt.Errorf("acquiring less than or equal to 0 elements is not supported, got: %d", n)
	}

	// Hold the lock so cancellation cannot broadcast between ctx.Err and Wait.
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cond.Broadcast()
	})
	defer stop() // ensure we don’t leak the callback

	for s.used+n > s.limit {
		if err := ctx.Err(); err != nil { // ctx already cancelled?
			return err
		}

		// Wait for change in semaphore state
		s.cond.Wait()
	}

	s.used += n

	return nil
}

func (s *AdjustableSemaphore) TryAcquire(n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if n <= 0 {
		return false
	}

	if s.used+n > s.limit || (s.fifo != nil && s.fifo.Len() > 0) { // no overtaking a FIFO queue
		return false
	}

	s.used += n

	return true
}

func (s *AdjustableSemaphore) SetLimit(limit int64) error {
	if limit <= 0 {
		return fmt.Errorf("SetLimit: limit must be > 0, got: %d", limit)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if limit == s.limit {
		return nil // no change
	}

	s.limit = limit
	s.cond.Broadcast()
	if s.fifo != nil {
		s.grantLocked()
	}

	return nil
}

func (s *AdjustableSemaphore) Release(n int64) {
	if n <= 0 {
		panic("Release: n must be > 0")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.used < n {
		panic("Release: cannot release more than acquired")
	}

	s.used -= n
	if s.fifo != nil {
		s.grantLocked()
	}
	s.cond.Broadcast()
}

// grantLocked hands units to the waiters at the head of the queue while they
// fit; one that does not fit holds back those behind it. s.mu is held.
func (s *AdjustableSemaphore) grantLocked() {
	for e := s.fifo.Front(); e != nil; e = s.fifo.Front() {
		w := e.Value.(*fifoWaiter)
		if s.used+w.n > s.limit {
			return
		}
		s.used += w.n
		s.fifo.Remove(e)
		close(w.ready)
	}
}

// Stats returns how much of the semaphore is held and its current limit.
func (s *AdjustableSemaphore) Stats() (used, limit int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.used, s.limit
}
