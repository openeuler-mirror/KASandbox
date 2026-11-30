//go:build linux

package server

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

// exportFailed is the error an upload gets from a memfile whose background
// export failed, as runV3/runV4 wrap it.
func exportFailed(cause error) error {
	return fmt.Errorf("memfile diff path: %w", fmt.Errorf("%w: %w", block.ErrMemoryExportFailed, cause))
}

// A failed memory export is latched, so the upload gives up at once instead of
// retrying it for the whole budget.
func TestFailedMemoryExportIsNotRetried(t *testing.T) {
	t.Parallel()

	require.False(t, isRetryableUploadErr(exportFailed(unix.ENOSPC)))
	require.False(t, isRetryableUploadErr(exportFailed(unix.EIO)))
	require.True(t, isRetryableUploadErr(errors.New("storage: 503")), "other errors are still retried")
}

// A resume of a build whose export failed is refused on this node before it
// takes a slot; other builds and other upload failures are not.
//
//nolint:paralleltest // shares the package's record of lost exports
func TestLostExportRefusesItsResume(t *testing.T) {
	markLostExport("build-lost-export", exportFailed(unix.EIO))
	markLostExport("build-upload-503", errors.New("storage: 503"))
	markLostExport("build-ok", nil)

	err := lostExportRefusal("sbx-1", "build-lost-export")
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "sbx-1")
	require.NoError(t, lostExportRefusal("sbx-2", "build-upload-503"))
	require.NoError(t, lostExportRefusal("sbx-3", "build-ok"))
	require.NoError(t, lostExportRefusal("sbx-4", "build-unknown"))

	lostExports.Lock()
	lostExports.at["build-lost-export"] = time.Now().Add(-lostExportTTL)
	lostExports.Unlock()
	require.NoError(t, lostExportRefusal("sbx-1", "build-lost-export"), "expired")
}

// The record stays bounded, dropping the oldest entry.
//
//nolint:paralleltest // shares the package's record of lost exports
func TestLostExportsStayBounded(t *testing.T) {
	lostExports.Lock()
	saved := lostExports.at
	lostExports.at = make(map[string]time.Time)
	for i := range lostExportsMax {
		lostExports.at[fmt.Sprintf("old-%d", i)] = time.Now().Add(-time.Hour + time.Duration(i)*time.Millisecond)
	}
	lostExports.Unlock()
	t.Cleanup(func() {
		lostExports.Lock()
		lostExports.at = saved
		lostExports.Unlock()
	})

	markLostExport("build-new", exportFailed(unix.EIO))
	lostExports.Lock()
	defer lostExports.Unlock()
	require.Len(t, lostExports.at, lostExportsMax)
	require.Contains(t, lostExports.at, "build-new")
	require.NotContains(t, lostExports.at, "old-0", "the oldest went")
}
