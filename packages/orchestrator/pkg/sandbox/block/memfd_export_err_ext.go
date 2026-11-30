package block

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// ErrMemoryExportFailed marks a failed background export of the guest memory
// from the memfd into the node-local cache file (ENOSPC, EIO, a failed
// comparison read). The export runs once and its result is latched: every
// later read of the diff and every upload attempt gets the same error, so a
// retry cannot help.
var ErrMemoryExportFailed = errors.New("memory export to the local cache failed")

var exportFailedCounter = utils.Must(otel.Meter("github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block").
	Int64Counter("orchestrator.memfd.export_failed",
		metric.WithDescription("Background memory exports from the memfd into the local cache that failed")))

// exportFailure marks err, the result of a background memory export into
// path, as ErrMemoryExportFailed, and logs and counts it when it happens. A
// cancelled export (the cache was closed) is not a failure and is returned as
// it is.
func exportFailure(ctx context.Context, path string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	exportFailedCounter.Add(ctx, 1)
	logger.L().Error(ctx, "memory export to the local cache failed", zap.String("path", path), zap.Error(err))

	return fmt.Errorf("%w: %w", ErrMemoryExportFailed, err)
}
