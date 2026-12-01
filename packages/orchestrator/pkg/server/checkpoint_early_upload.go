package server

import (
	"context"
	"os"

	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
)

// checkpointEarlyUpload (E2B_CHECKPOINT_EARLY_UPLOAD=1) uploads a resume-fresh checkpoint's data objects right after
// the snapshot; the metadata (it gets the prefetch mapping collected after the resume) and the header swap wait for
// the upload step.
var checkpointEarlyUpload = os.Getenv("E2B_CHECKPOINT_EARLY_UPLOAD") == "1"

// checkpointUploadsAsync reads PeerToPeerAsyncCheckpointFlag once per checkpoint: a flip between the early upload and
// runCheckpointUpload would start the bodies for a synchronous upload and then cancel them under a background one.
func (s *Server) checkpointUploadsAsync(ctx context.Context, res *snapshotResult) bool {
	if res.asyncCheckpoint == nil {
		async := s.featureFlags.BoolFlag(ctx, featureflags.PeerToPeerAsyncCheckpointFlag)
		res.asyncCheckpoint = &async
	}

	return *res.asyncCheckpoint
}

// startCheckpointBodies starts the early upload of res's data objects. The caller defers the returned function, which
// stops an upload Run has not consumed, for the paths that fail before the upload step.
func (s *Server) startCheckpointBodies(ctx context.Context, res *snapshotResult) func() {
	if !checkpointEarlyUpload || res.upload == nil || s.checkpointUploadsAsync(ctx, res) {
		return func() {}
	}
	upCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uploadTimeout)
	if !res.upload.StartBodies(upCtx) {
		cancel()

		return func() {}
	}

	return func() {
		res.upload.StopBodies()
		cancel()
	}
}
