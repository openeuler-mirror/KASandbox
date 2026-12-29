//go:build linux

package block

import (
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// Slice reads the mapping without the lock, so a Close in between must leave it a slice that only faults when read.
func TestSliceRacingClose(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for i := range 20_000 {
		c, err := NewCache(4*header.PageSize, header.PageSize, filepath.Join(dir, strconv.Itoa(i%64)), true)
		require.NoError(t, err)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				<-start
				for {
					b, err := c.Slice(header.PageSize, header.PageSize)
					var closed *CacheClosedError
					if errors.As(err, &closed) {
						return
					}
					if err != nil || len(b) != header.PageSize {
						t.Errorf("slice of %d bytes, error %v", len(b), err)

						return
					}
				}
			})
		}
		close(start)
		require.NoError(t, c.Close())
		wg.Wait()
	}
}
