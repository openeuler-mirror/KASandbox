//go:build linux

package userfaultfd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

const (
	pageStateUnloaded uint32 = 0
	pageStateData     uint32 = 1
	pageStateZero     uint32 = 2
)

// ErrBaseLeaseReleased indicates an operation attempted after Release began.
var ErrBaseLeaseReleased = errors.New("shared baseline lease released")

type baseResource interface {
	fd() int
	copyPage(offset int64, data []byte) error
	close() error
}

// BaseStore owns one baseline per build while at least one lease exists: a
// sealed memfd the build's sandboxes map MAP_PRIVATE as guest RAM (CoW).
//
// Sources belong to callers and are never retained by the store.
type BaseStore struct {
	mu      sync.Mutex
	entries map[string]*baseEntry
	create  func(int64, int64) (baseResource, error)
}

type baseEntry struct {
	size, pageSize int64
	refs           int
	resource       baseResource
	pageState      []atomic.Uint32
	mu             sync.Mutex
	loading        map[int64]chan struct{}
}

// NewBaseStore creates a host-local registry with no idle baseline cache.
func NewBaseStore() *BaseStore {
	return &BaseStore{entries: make(map[string]*baseEntry), create: newSharedBaseResource}
}

// Acquire requires the immutable build identity and identical layout for all leases.
func (s *BaseStore) Acquire(buildID string, size, pageSize int64) (*BaseLease, error) {
	// Power-of-two host pages must contain whole snapshot blocks.
	validPageSize := pageSize >= header.PageSize && pageSize&(pageSize-1) == 0
	if buildID == "" || !validPageSize || size <= 0 || size%pageSize != 0 {
		return nil, fmt.Errorf("invalid shared baseline layout: build=%q size=%d pageSize=%d", buildID, size, pageSize)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[buildID]
	if e != nil && (e.size != size || e.pageSize != pageSize) {
		return nil, fmt.Errorf("shared baseline layout mismatch for build %q", buildID)
	}
	if e == nil {
		resource, err := s.create(size, pageSize)
		if err != nil {
			return nil, fmt.Errorf("create shared baseline: %w", err)
		}
		e = &baseEntry{
			size:      size,
			pageSize:  pageSize,
			resource:  resource,
			pageState: make([]atomic.Uint32, size/pageSize),
			loading:   make(map[int64]chan struct{}),
		}
		s.entries[buildID] = e
	}
	e.refs++
	return &BaseLease{store: s, key: buildID, entry: e, done: make(chan struct{})}, nil
}

// BaseLease is independently releasable. Release waits for this lease's operations.
type BaseLease struct {
	store      *BaseStore
	key        string
	entry      *baseEntry
	mu         sync.RWMutex
	released   bool
	active     sync.WaitGroup
	done       chan struct{}
	releaseErr error
}

func (l *BaseLease) begin() error {
	l.mu.RLock()
	if l.released {
		l.mu.RUnlock()
		return ErrBaseLeaseReleased
	}
	l.active.Add(1)
	l.mu.RUnlock()
	return nil
}

func (l *BaseLease) end() { l.active.Done() }

func (l *BaseLease) Size() int64 { return l.entry.size }

// FD returns the baseline memfd; pass it to the VMM as /proc/<pid>/fd/<fd>.
func (l *BaseLease) FD() (int, error) {
	if err := l.begin(); err != nil {
		return 0, err
	}
	defer l.end()

	return l.entry.resource.fd(), nil
}

// EnsurePage makes the host page at offset resident in the baseline and reports
// whether it is a zero hole, which the caller installs in its own mapping
// instead of waking. Concurrent callers for one page are serialized.
func (l *BaseLease) EnsurePage(ctx context.Context, offset int64, source PageReader) (zero bool, err error) {
	if err := l.begin(); err != nil {
		return false, err
	}
	defer l.end()
	e := l.entry
	if offset < 0 || offset >= e.size || offset%e.pageSize != 0 {
		return false, fmt.Errorf("invalid shared baseline offset %d", offset)
	}
	idx := offset / e.pageSize
	if st := e.pageState[idx].Load(); st != pageStateUnloaded {
		return st == pageStateZero, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		e.mu.Lock()
		// pageState holds published pages and zero holes alike.
		if st := e.pageState[idx].Load(); st != pageStateUnloaded {
			e.mu.Unlock()
			return st == pageStateZero, nil
		}
		if done := e.loading[offset]; done != nil {
			e.mu.Unlock()
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-done:
				continue
			}
		}
		done := make(chan struct{})
		e.loading[offset] = done
		e.mu.Unlock()

		zero, err := l.loadPage(ctx, offset, source)
		e.mu.Lock()
		// A failed fill is not recorded: the next waiter retries it.
		if err == nil {
			if zero {
				e.pageState[idx].Store(pageStateZero)
			} else {
				e.pageState[idx].Store(pageStateData)
			}
		}
		delete(e.loading, offset)
		close(done)
		e.mu.Unlock()
		if err != nil {
			return false, err
		}
		return zero, nil
	}
}

func (l *BaseLease) loadPage(ctx context.Context, offset int64, source PageReader) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	pageSize := l.entry.pageSize
	// UFFDIO_COPY reads from page during the ioctl, so a plain buffer is enough.
	page := make([]byte, pageSize)
	n, err := source.ReadAt(ctx, page, offset)
	if err != nil {
		return false, fmt.Errorf("read shared baseline: %w", err)
	}
	if int64(n) != pageSize {
		return false, fmt.Errorf("short shared baseline read: %d/%d", n, pageSize)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	zero := true
	for _, b := range page {
		if b != 0 {
			zero = false
			break
		}
	}
	if zero {
		return true, nil
	}
	if err := l.entry.resource.copyPage(offset, page); err != nil {
		return false, err
	}
	return false, nil
}

// Release is idempotent, including concurrent calls. The last lease drains its
// operations before deleting the registry entry and closing the mapping.
func (l *BaseLease) Release() error {
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		<-l.done
		return l.releaseErr
	}
	l.released = true
	l.mu.Unlock()
	l.active.Wait()
	l.store.mu.Lock()
	l.entry.refs--
	if l.entry.refs == 0 {
		l.releaseErr = l.entry.resource.close()
		delete(l.store.entries, l.key)
	}
	l.store.mu.Unlock()
	close(l.done)
	return l.releaseErr
}
