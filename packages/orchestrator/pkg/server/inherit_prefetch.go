package server

import (
	"context"
	"os"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// E2B_INHERIT_PREFETCH (checkpoint, pause or all) gives the snapshots of those operations the startup prefetch list
// of the source template, which SameVersionTemplate drops; the memory layout is unchanged, so its offsets still apply.
var inheritPrefetch = os.Getenv("E2B_INHERIT_PREFETCH")

func inheritPrefetchFor(kind string) bool {
	return inheritPrefetch == "all" || inheritPrefetch == kind
}

// inheritParentPrefetch overlays the prefetch list of sbx's template on buildID, whose snapshot is already cached.
func (s *Server) inheritParentPrefetch(ctx context.Context, sbx *sandbox.Sandbox, buildID string) {
	meta, err := sbx.Template.Metadata()
	if err != nil || meta.Prefetch == nil || meta.Prefetch.Memory == nil {
		return
	}
	if err := s.templateCache.SetPrefetchOverlay(buildID, meta.Prefetch); err != nil {
		logger.L().Warn(ctx, "failed to inherit parent prefetch", logger.WithBuildID(buildID), zap.Error(err))
	}
}
