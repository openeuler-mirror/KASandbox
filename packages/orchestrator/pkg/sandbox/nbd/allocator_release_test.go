//go:build linux

package nbd

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/nbd/testutils"
	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

func TestIndexAnyAllocatorReleaseRetriesStateErrors(t *testing.T) {
	oldSysBlockDir := sysBlockDir
	sysBlockDir = t.TempDir()
	t.Cleanup(func() {
		sysBlockDir = oldSysBlockDir
	})

	// A regular file at nbd7 makes /sys/block/nbd7/pid fail with ENOTDIR, so
	// every state check errors. ReleaseDevice must keep retrying until its
	// timeout instead of returning the sysfs error.
	require.NoError(t, os.WriteFile(filepath.Join(sysBlockDir, "nbd7"), []byte("not a directory"), 0o600))

	allocator := NewIndexAnyAllocator(uuid.NewString(), uuid.NewString())
	err := allocator.ReleaseDevice(t.Context(), 7,
		WithInfiniteRetry(),
		WithTimeout(250*time.Millisecond),
	)

	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestIndexAnyAllocatorReleaseStopsOnForeignBackend(t *testing.T) {
	mnt, allocator, idx := newIndexAnyTestMount(t)
	expected := mnt.backendID
	require.NotEmpty(t, expected)

	err := allocator.ReleaseDevice(t.Context(), idx,
		WithInfiniteRetry(),
		WithTimeout(2*time.Second),
		WithForceDisconnect(),
		WithExpectedBackend(expected+"-other"),
	)
	require.NoError(t, err)

	assertDeviceStillOwned(t, idx, expected)
}

func TestIndexAnyAllocatorReleaseHonorsCanceledContext(t *testing.T) {
	mnt, allocator, idx := newIndexAnyTestMount(t)
	require.NotEmpty(t, mnt.backendID)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := allocator.ReleaseDevice(ctx, idx,
		WithInfiniteRetry(),
		WithTimeout(2*time.Second),
		WithForceDisconnect(),
		WithExpectedBackend(mnt.backendID),
	)
	require.ErrorIs(t, err, context.Canceled)

	assertDeviceStillOwned(t, idx, mnt.backendID)
}

func newIndexAnyTestMount(t *testing.T) (*DirectPathMount, *IndexAnyAllocator, DeviceSlot) {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Skip("the nbd requires root privileges to run")
	}
	if _, err := os.Stat("/sys/module/nbd"); err != nil {
		t.Skip("nbd module is not loaded")
	}
	if err := CheckBackendIdentifierSupport(); err != nil {
		t.Skipf("NBD backend identifiers are unavailable: %v", err)
	}

	featureFlags, err := featureflags.NewClient()
	require.NoError(t, err)

	const (
		size      = 10 * 1024 * 1024
		blockSize = header.RootfsBlockSize
	)

	source, err := testutils.NewZeroDevice(size, blockSize)
	require.NoError(t, err)

	cache, err := block.NewCache(size, blockSize, filepath.Join(t.TempDir(), "cow.cache"), false)
	require.NoError(t, err)

	overlay := block.NewOverlay(source, cache)
	t.Cleanup(func() {
		_ = overlay.Close()
	})

	allocator := NewIndexAnyAllocator(uuid.NewString(), uuid.NewString())
	mnt := NewDirectPathMount(overlay, allocator, featureFlags)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := mnt.Close(ctx); err != nil {
			t.Logf("failed to close test NBD mount: %v", err)
		}
	})

	idx, err := mnt.Open(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, DeviceSlot(math.MaxUint32), idx)

	return mnt, allocator, idx
}

func assertDeviceStillOwned(t *testing.T, idx DeviceSlot, backendID string) {
	t.Helper()

	connected, err := isDeviceConnectedIn(sysBlockDir, idx)
	require.NoError(t, err)
	assert.True(t, connected, "foreign or canceled release must not disconnect the device")

	got, err := readBackendIdentifier(idx)
	require.NoError(t, err)
	assert.Equal(t, backendID, got)
}
