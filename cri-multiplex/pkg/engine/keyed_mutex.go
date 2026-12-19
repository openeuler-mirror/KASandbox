package engine

import (
	"context"
	"sync"
)

// keyedMutex 是按键取用的一组互斥锁。每个键的锁带引用计数，持有者和等待者都计入；计数归零时
// 条目从表里删掉，所以表的大小只跟正在使用的键有关，不随用过的键增长。零值可用。
type keyedMutex struct {
	mu      sync.Mutex
	entries map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

// keyedLock 是一次成功加锁的凭据，Unlock 只能调用一次。
type keyedLock struct {
	km  *keyedMutex
	key string
	ent *keyedEntry
}

func (k *keyedMutex) ref(key string) *keyedEntry {
	k.mu.Lock()
	if k.entries == nil {
		k.entries = make(map[string]*keyedEntry)
	}
	ent := k.entries[key]
	if ent == nil {
		ent = &keyedEntry{}
		k.entries[key] = ent
	}
	ent.refs++
	k.mu.Unlock()
	return ent
}

func (k *keyedMutex) unref(key string, ent *keyedEntry) {
	k.mu.Lock()
	ent.refs--
	if ent.refs == 0 && k.entries[key] == ent {
		delete(k.entries, key)
	}
	k.mu.Unlock()
}

// TryLock 拿不到锁时立即返回 false。
func (k *keyedMutex) TryLock(key string) (*keyedLock, bool) {
	ent := k.ref(key)
	if ent.mu.TryLock() {
		return &keyedLock{km: k, key: key, ent: ent}, true
	}
	k.unref(key, ent)
	return nil, false
}

// Lock 阻塞加锁，等待随 ctx 取消；取消时返回 ctx.Err()。
func (k *keyedMutex) Lock(ctx context.Context, key string) (*keyedLock, error) {
	ent := k.ref(key)
	if ent.mu.TryLock() {
		return &keyedLock{km: k, key: key, ent: ent}, nil
	}
	acquired := make(chan struct{})
	go func() {
		ent.mu.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
		return &keyedLock{km: k, key: key, ent: ent}, nil
	case <-ctx.Done():
		// 等待的 goroutine 最终仍会拿到锁，由善后 goroutine 立即释放并归还引用。
		go func() {
			<-acquired
			ent.mu.Unlock()
			k.unref(key, ent)
		}()
		return nil, ctx.Err()
	}
}

func (l *keyedLock) Unlock() {
	l.ent.mu.Unlock()
	l.km.unref(l.key, l.ent)
}

// size 返回表里现有的条目数。
func (k *keyedMutex) size() int {
	k.mu.Lock()
	n := len(k.entries)
	k.mu.Unlock()
	return n
}
