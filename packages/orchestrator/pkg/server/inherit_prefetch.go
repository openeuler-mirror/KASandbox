package server

import (
	"context"
	"os"

	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// E2B_INHERIT_PREFETCH set to checkpoint, pause or all makes the snapshots
// those operations produce start out with the startup prefetch list of the
// source sandbox's template. Snapshot metadata used to carry no list
// (SameVersionTemplate drops it), so the resume right after could only fault
// pages in one at a time; on Kunpeng 950 each fault is a 2 MiB huge page copy, and
// at 100 concurrent the wait for envd after a resume from a checkpoint takes
// over 70 ms. The memory layout does not change, so the offsets in the list
// apply to the new snapshot directly, while the page contents still come from
// the new snapshot; the preloaded pages are also recorded by the collector,
// whose later list is a superset of this one and replaces it.
var inheritPrefetch = os.Getenv("E2B_INHERIT_PREFETCH")

func inheritPrefetchFor(kind string) bool {
	return inheritPrefetch == "all" || inheritPrefetch == kind
}

// inheritParentPrefetch sets the prefetch list of the template sbx uses as the
// in-memory overlay of buildID (the snapshot is already in the cache).
func (s *Server) inheritParentPrefetch(ctx context.Context, sbx *sandbox.Sandbox, buildID string) {
	meta, err := sbx.Template.Metadata()
	if err != nil || meta.Prefetch == nil || meta.Prefetch.Memory == nil {
		return
	}

	if err := s.templateCache.SetPrefetchOverlay(buildID, meta.Prefetch); err != nil {
		logger.L().Warn(ctx, "failed to inherit parent prefetch", logger.WithBuildID(buildID), zap.Error(err))
	}
}
