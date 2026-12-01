package utils

import "sync"

// WaitMap allows you to wait for functions with given keys and execute them only once.
type WaitMap struct {
	mu sync.Mutex
	m  map[int64]*waitMapEntry
}

type waitMapEntry struct {
	once func() error
}

func NewWaitMap() *WaitMap {
	return &WaitMap{
		m: make(map[int64]*waitMapEntry),
	}
}

// Wait waits for the function with the given key to be executed.
// If the function is already executing, it waits for it to finish.
// If the function is not yet executing, it executes the function and returns its result.
// A successful result is kept for good; a failure is not: callers already waiting share it, later callers execute
// the function again, so a transient error does not stay attached to the key.
func (m *WaitMap) Wait(key int64, fn func() error) error {
	m.mu.Lock()

	entry, ok := m.m[key]
	if !ok {
		entry = &waitMapEntry{once: sync.OnceValue(fn)}
		m.m[key] = entry
	}

	m.mu.Unlock()

	err := entry.once()
	if err != nil {
		m.mu.Lock()
		if m.m[key] == entry {
			delete(m.m, key)
		}
		m.mu.Unlock()
	}

	return err
}
