package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func eventually(cond func() bool) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

// 没有持有者也没有等待者时，表里不留条目；有等待者时条目留着，等待被取消后同样归还。
func TestKeyedMutexReclaimsEntries(t *testing.T) {
	var km keyedMutex
	held, err := km.Lock(context.Background(), "a")
	if err != nil || km.size() != 1 {
		t.Fatalf("Lock = %v, size %d, want one entry", err, km.size())
	}
	if _, ok := km.TryLock("a"); ok {
		t.Fatal("TryLock on a held key should fail")
	}
	if l, ok := km.TryLock("b"); !ok || km.size() != 2 {
		t.Fatalf("TryLock on a free key = %v, size %d", ok, km.size())
	} else {
		l.Unlock()
	}
	if km.size() != 1 {
		t.Fatalf("size after releasing b = %d, want 1", km.size())
	}

	waiter := make(chan *keyedLock, 1)
	go func() {
		l, _ := km.Lock(context.Background(), "a")
		waiter <- l
	}()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() {
		_, err := km.Lock(ctx, "a")
		canceled <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Lock = %v, want context.Canceled", err)
	}
	if km.size() != 1 {
		t.Fatalf("size with a holder and waiters = %d, want 1", km.size())
	}
	held.Unlock()
	next := <-waiter
	if next == nil || km.size() != 1 {
		t.Fatalf("waiter got %v, size %d, want the lock and one entry", next, km.size())
	}
	next.Unlock()
	if !eventually(func() bool { return km.size() == 0 }) {
		t.Fatalf("size after everyone left = %d, want 0", km.size())
	}
}

// 同一个键互斥，不同键互不影响。计数不另加保护，在 -race 下运行。
func TestKeyedMutexMutualExclusion(t *testing.T) {
	var km keyedMutex
	const keys, workers, rounds = 8, 32, 200
	counters := make([]int, keys)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				k := (w + r) % keys
				l, err := km.Lock(context.Background(), fmt.Sprintf("key-%d", k))
				if err != nil {
					t.Errorf("Lock: %v", err)
					return
				}
				counters[k]++
				l.Unlock()
			}
		}(w)
	}
	wg.Wait()
	total := 0
	for _, c := range counters {
		total += c
	}
	if total != workers*rounds {
		t.Fatalf("total = %d, want %d", total, workers*rounds)
	}
	if !eventually(func() bool { return km.size() == 0 }) {
		t.Fatalf("size after all workers left = %d, want 0", km.size())
	}
}

// 沙箱建了又清理之后，CRI sandbox ID 和 e2b sandbox ID 的锁都不留条目。
func TestOperationLocksReclaimedAfterCleanup(t *testing.T) {
	e := newTestGRPCE2BEngine(&fakeSandboxServiceClient{})
	for i := 0; i < 100; i++ {
		uid := fmt.Sprintf("uid-%d", i)
		if _, err := e.RunPodSandbox(context.Background(), resumeRunReq(uid, fmt.Sprintf("sbx-%d", i))); err != nil {
			t.Fatalf("RunPodSandbox %s: %v", uid, err)
		}
		stopAndRemovePod(t, e, uid)
	}
	if n := len(e.tracker.List()); n != 0 {
		t.Fatalf("pods left = %d, want 0", n)
	}
	if !eventually(func() bool { return e.opLocks.size() == 0 }) {
		t.Fatalf("lock entries left after 100 create and cleanup rounds = %d, want 0", e.opLocks.size())
	}
}

// 管理操作结束后放掉操作锁，Pod 还在也不留条目。
func TestOperationLockReleasedAfterAdminPause(t *testing.T) {
	e := newAdminOpsTestEngine(t, &fakeSandboxServiceClient{})
	if _, _, err := e.AdminPause(context.Background(), adminOp("op-1"), 0); err != nil {
		t.Fatalf("AdminPause: %v", err)
	}
	if n := e.opLocks.size(); n != 0 {
		t.Fatalf("lock entries left after AdminPause = %d, want 0", n)
	}
}
