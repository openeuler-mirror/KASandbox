package utils

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitMapCachesSuccess(t *testing.T) {
	m := NewWaitMap()
	var calls atomic.Int32
	fn := func() error {
		calls.Add(1)

		return nil
	}

	for range 3 {
		if err := m.Wait(1, fn); err != nil {
			t.Fatalf("Wait() error: %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("function executed %d times, want 1", got)
	}
}

func TestWaitMapRetriesAfterFailure(t *testing.T) {
	m := NewWaitMap()
	var calls atomic.Int32
	errFetch := errors.New("fetch failed")
	fn := func() error {
		if calls.Add(1) == 1 {
			return errFetch
		}

		return nil
	}

	if err := m.Wait(7, fn); !errors.Is(err, errFetch) {
		t.Fatalf("first Wait() = %v, want %v", err, errFetch)
	}
	if err := m.Wait(7, fn); err != nil {
		t.Fatalf("second Wait() = %v, want nil after retry", err)
	}
	if err := m.Wait(7, fn); err != nil {
		t.Fatalf("third Wait() = %v, want cached success", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("function executed %d times, want 2", got)
	}
}

func TestWaitMapConcurrentCallersShareOneExecution(t *testing.T) {
	m := NewWaitMap()
	var calls atomic.Int32
	release := make(chan struct{})
	errFetch := errors.New("fetch failed")
	fn := func() error {
		calls.Add(1)
		<-release

		return errFetch
	}

	var wg, started sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		started.Add(1)
		go func() {
			defer wg.Done()
			started.Done()
			errs[i] = m.Wait(3, fn)
		}()
	}
	// Let every goroutine enter Wait before the single execution finishes.
	started.Wait()
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("function executed %d times by concurrent callers, want 1", got)
	}
	for i, err := range errs {
		if !errors.Is(err, errFetch) {
			t.Fatalf("caller %d got %v, want %v", i, err, errFetch)
		}
	}
}
