package server

import (
	"context"
	"os"

	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
)

// checkpointEarlyUpload (E2B_CHECKPOINT_EARLY_UPLOAD=1) makes a resume-fresh
// checkpoint start uploading the data objects of the snapshot (memfile and
// rootfs bodies and headers, snapfile) right after the snapshot, so that the
// upload overlaps the wait for a starting slot and the resume of the new
// sandbox. Only the metadata object, which gets the prefetch mapping
// collected after the resume, and the final header swap are left to the
// checkpoint upload step, and the RPC still returns only once every object
// is uploaded. Default off.
var checkpointEarlyUpload = os.Getenv("E2B_CHECKPOINT_EARLY_UPLOAD") == "1"

// startCheckpointBodies starts the early upload of the data objects of res
// when checkpointEarlyUpload is set and the checkpoint uploads synchronously.
// The caller defers the returned function, which stops an upload Run has not
// consumed, for the paths that fail before the upload step.
func (s *Server) startCheckpointBodies(ctx context.Context, res *snapshotResult) func() {
	if !checkpointEarlyUpload || res.upload == nil || s.featureFlags.BoolFlag(ctx, featureflags.PeerToPeerAsyncCheckpointFlag) {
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
