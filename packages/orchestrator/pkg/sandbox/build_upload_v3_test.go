//go:build linux

package sandbox

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
)

func TestStartBodies_OnlySplitsUncompressedV3(t *testing.T) {
	t.Parallel()

	compressed := storage.CompressConfig{Enabled: true, Type: "zstd"}
	for name, u := range map[string]*Upload{
		"memfile compressed": {mem: compressed},
		"rootfs compressed":  {root: compressed},
		"v4 headers":         {useV4: true},
		"already started":    {bodies: &bodyUpload{}},
	} {
		started := u.StartBodies(t.Context())
		assert.False(t, started, name)
	}
}

func TestStopBodies_NoopWithoutStart(t *testing.T) {
	t.Parallel()

	(&Upload{}).StopBodies()
}

func TestRunV3_ReturnsEarlyBodyError(t *testing.T) {
	t.Parallel()

	bodyErr := errors.New("body upload failed")
	b := &bodyUpload{cancel: func() {}, done: make(chan struct{}), err: bodyErr}
	close(b.done)
	u := &Upload{bodies: b}

	// The snapshot is nil: Run must report the body error before it touches
	// the metadata object or the headers.
	err := u.runV3(t.Context())
	require.ErrorIs(t, err, bodyErr)
}

func TestRunV3_StopsWaitingOnContext(t *testing.T) {
	t.Parallel()

	cancelled := false
	b := &bodyUpload{cancel: func() { cancelled = true }, done: make(chan struct{})}
	u := &Upload{bodies: b}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := u.runV3(ctx)
	require.ErrorIs(t, err, context.Canceled)

	// StopBodies cancels the body upload and waits for it to return.
	close(b.done)
	u.StopBodies()
	assert.True(t, cancelled)
}
