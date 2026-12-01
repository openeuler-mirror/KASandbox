package factories

import (
	"context"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/storage"
)

// recoverLinkedObjects runs before the node serves: the memfile objects that
// E2B_FS_STORE_LINK linked before their data was on disk and that a stop left
// marked are written back, or removed when the host rebooted since
// (storage.RecoverLinkedObjects). It looks at the local template and build
// cache storage whatever E2B_FS_STORE_LINK says now, as a previous run may
// have had it on.
func recoverLinkedObjects(ctx context.Context, template storage.Spec) {
	specs := []storage.Spec{template}
	if build, err := cfg.BuildCacheStorage(); err == nil {
		specs = append(specs, build)
	}

	var roots []string
	for _, s := range specs {
		if s.Provider == storage.LocalStorageProvider && s.BasePath != "" && !slices.Contains(roots, s.BasePath) {
			roots = append(roots, s.BasePath)
		}
	}
	if len(roots) == 0 {
		return
	}

	start := time.Now()
	writtenBack, removed, errs := storage.RecoverLinkedObjects(roots...)
	fields := []zap.Field{
		zap.Strings("roots", roots),
		zap.Int("written_back", writtenBack),
		zap.Int("removed", removed),
		zap.Errors("errors", errs),
		zap.Duration("took", time.Since(start)),
	}
	switch {
	case removed > 0 || len(errs) > 0:
		logger.L().Warn(ctx, "linked memfile objects checked after a stop", fields...)
	case writtenBack > 0:
		logger.L().Info(ctx, "linked memfile objects checked after a stop", fields...)
	}
}
