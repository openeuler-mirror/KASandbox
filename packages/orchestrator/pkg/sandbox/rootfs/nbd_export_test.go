package rootfs

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

// blockSizeOnly is a device NewOverlay can wrap; the eject never reads it.
type blockSizeOnly struct{ block.ReadonlyDevice }

func (blockSizeOnly) BlockSize() int64 { return 4096 }

func TestEjectAndStopSandboxRefusesAnUnflushedRootfs(t *testing.T) {
	t.Parallel()
	cache, err := block.NewCache(4*4096, 4096, filepath.Join(t.TempDir(), "cache"), false)
	require.NoError(t, err)
	o := &NBDProvider{overlay: block.NewOverlay(blockSizeOnly{}, cache), finishedOperations: make(chan error, 1)}

	// The device flush failed with EIO: the cache lacks writes the guest was
	// told had completed.
	eio := errors.New("input/output error")
	got, err := o.ejectAndStopSandbox(context.Background(), func(context.Context) error {
		o.finishedOperations <- eio

		return eio
	})

	require.ErrorIs(t, err, eio)
	require.Nil(t, got)
}
