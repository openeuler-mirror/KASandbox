package server

import (
	"context"
	"slices"
	"sync"

	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	orchestratorinfo "github.com/e2b-dev/infra/packages/shared/pkg/grpc/orchestrator-info"
)

// nodeLeaving reports a node that drains or shuts down. Its node-local cache,
// often the only copy of a snapshot whose upload still runs, is emptied by the
// next start, and nomad kills the process once its kill_timeout runs out.
func (s *Server) nodeLeaving() bool {
	switch s.info.GetStatus().Status {
	case orchestratorinfo.ServiceInfoStatus_Draining, orchestratorinfo.ServiceInfoStatus_ShuttingDown:
		return true
	default:
		return false
	}
}

// pauseWaitsForUpload reports whether a Pause returns only once its snapshot
// is uploaded: with the pause-wait-upload flag, and always on a node that is
// leaving. There a Pause answered before its upload ended would tell the api
// the sandbox is paused while the snapshot can still die with the process.
func (s *Server) pauseWaitsForUpload(ctx context.Context) bool {
	return s.nodeLeaving() || s.featureFlags.BoolFlag(ctx, featureflags.PauseWaitUploadFlag)
}

// uploadingBuilds holds the builds whose snapshot upload runs in the
// background, for the shutdown to name those it gives up on.
var uploadingBuilds struct {
	mu sync.Mutex
	n  map[string]int
}

// trackUpload records build as uploading until the returned function is called.
func trackUpload(build string) func() {
	uploadingBuilds.mu.Lock()
	if uploadingBuilds.n == nil {
		uploadingBuilds.n = make(map[string]int)
	}
	uploadingBuilds.n[build]++
	uploadingBuilds.mu.Unlock()

	var once sync.Once

	return func() {
		once.Do(func() {
			uploadingBuilds.mu.Lock()
			defer uploadingBuilds.mu.Unlock()
			if uploadingBuilds.n[build]--; uploadingBuilds.n[build] <= 0 {
				delete(uploadingBuilds.n, build)
			}
		})
	}
}

// pendingUploads lists the builds whose upload has not ended, sorted.
func pendingUploads() []string {
	uploadingBuilds.mu.Lock()
	defer uploadingBuilds.mu.Unlock()

	builds := make([]string, 0, len(uploadingBuilds.n))
	for b := range uploadingBuilds.n {
		builds = append(builds, b)
	}
	slices.Sort(builds)

	return builds
}
