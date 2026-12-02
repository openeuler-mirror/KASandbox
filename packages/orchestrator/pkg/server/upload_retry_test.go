//go:build linux

package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/build"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
)

func TestIsRetryableUploadErr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		err       error
		retryable bool
	}{
		{"no diff", build.NoDiffError{}, false},
		{"object not exist", storage.ErrObjectNotExist, false},
		{"object not exist wrapped", fmt.Errorf("load: %w", storage.ErrObjectNotExist), false},
		{"parent cancelled", context.Canceled, false},
		{"deferred seal failed", build.ErrDeferredSealFailed, false},
		{"deferred seal failed wrapped", fmt.Errorf("rootfs diff path: %w", build.ErrDeferredSealFailed), false},
		{"memory export ENOSPC", exportFailed(unix.ENOSPC), false},
		{"memory export EIO", exportFailed(unix.EIO), false},
		{"local file removed", fmt.Errorf("rootfs.ext4 upload: %w", fmt.Errorf("failed to open local file /orchestrator/build/x: %w",
			&fs.PathError{Op: "open", Path: "/orchestrator/build/x", Err: syscall.ENOENT})), false},
		{"local file permission denied", fmt.Errorf("memfile upload: %w",
			&fs.PathError{Op: "open", Path: "/orchestrator/build/x", Err: syscall.EACCES}), true},
		{"per-attempt deadline", context.DeadlineExceeded, true},
		{"gcs 503", errors.New("server error (503)"), true},
		{"unknown", errors.New("boom"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.retryable, isRetryableUploadErr(tt.err))
		})
	}
}

// exportFailed wraps a failed memory export as runV3/runV4 do.
func exportFailed(cause error) error {
	return fmt.Errorf("memfile diff path: %w", fmt.Errorf("%w: %w", block.ErrMemoryExportFailed, cause))
}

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
}
