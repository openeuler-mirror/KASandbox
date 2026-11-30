//go:build linux

package network

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator"
)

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
