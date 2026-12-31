//go:build linux

package sandbox

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// A resource that arrives while a failed start is being torn down must still be released.
func TestCleanupAddRacingRunIsNotLost(t *testing.T) {
	t.Parallel()

	add := map[string]func(*Cleanup, context.Context, func(context.Context) error){
		"normal":   (*Cleanup).Add,
		"priority": (*Cleanup).AddPriority,
	}
	for name, add := range add {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var lost int
			for range 100_000 {
				c := NewCleanup()
				var ran atomic.Int32
				start := make(chan struct{})
				var wg sync.WaitGroup
				wg.Go(func() {
					<-start
					add(c, t.Context(), func(context.Context) error { ran.Add(1); return nil })
				})
				wg.Go(func() {
					<-start
					_ = c.Run(t.Context())
				})
				close(start)
				wg.Wait()
				require.LessOrEqual(t, ran.Load(), int32(1))
				if ran.Load() == 0 {
					lost++
				}
			}
			require.Zero(t, lost, "cleanups added while Run started never ran")
		})
	}
}

// A cleanup may itself add one, which runs at once.
func TestCleanupAddFromCleanup(t *testing.T) {
	t.Parallel()

	c := NewCleanup()
	var order []string
	c.Add(t.Context(), func(ctx context.Context) error {
		order = append(order, "outer")
		c.Add(ctx, func(context.Context) error { order = append(order, "inner"); return nil })

		return nil
	})
	require.NoError(t, c.Run(t.Context()))
	require.Equal(t, []string{"outer", "inner"}, order)
}
