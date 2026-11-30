package block

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestExportFailureMarksTheLatchedError(t *testing.T) {
	t.Parallel()

	require.NoError(t, exportFailure(t.Context(), "memfile", nil))

	cancelled := fmt.Errorf("copy: %w", context.Canceled)
	require.Same(t, cancelled, exportFailure(t.Context(), "memfile", cancelled), "a closed cache is not a failure")
	require.NotErrorIs(t, exportFailure(t.Context(), "memfile", cancelled), ErrMemoryExportFailed)

	for _, cause := range []error{unix.ENOSPC, unix.EIO, errors.Join(unix.EIO, errors.New("close memfd: bad fd"))} {
		err := exportFailure(t.Context(), "memfile", fmt.Errorf("pwrite: %w", cause))
		require.ErrorIs(t, err, ErrMemoryExportFailed)
		require.ErrorIs(t, err, cause, "the cause stays visible")
	}
}
