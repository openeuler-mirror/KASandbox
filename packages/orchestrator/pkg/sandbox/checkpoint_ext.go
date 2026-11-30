package sandbox

import (
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
)

// FirecrackerSupportsCheckpoints reports whether the sandbox's Firecracker
// binary has the snapshot API local checkpoints use (see
// fc.FCSupportsCheckpoints).
func (s *Sandbox) FirecrackerSupportsCheckpoints() bool {
	return fc.FCSupportsCheckpoints(s.Config.FirecrackerConfig.FirecrackerPath(s.config))
}

// TrackDirtyPages reports whether the sandbox's VM was started with dirty page
// tracking armed, which an incremental checkpoint needs.
func (s *Sandbox) TrackDirtyPages() bool {
	p := s.fcProcess()

	return p != nil && p.TrackDirtyPages()
}
