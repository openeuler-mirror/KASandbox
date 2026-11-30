package utils

import (
	"container/list"
	"context"
	"fmt"
)

// Stats returns how much of the semaphore is held and its current limit.
func (s *AdjustableSemaphore) Stats() (used, limit int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.used, s.limit
}

// fifoWaiters is the queue of a semaphore made by NewFIFOAdjustableSemaphore.
type fifoWaiters struct {
	list.List
}

type fifoWaiter struct {
	n     int64
	ready chan struct{}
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

func (s *AdjustableSemaphore) fifoAcquire(ctx context.Context, n int64) error {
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
