//go:build linux

package sandbox

import (
	"context"

	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
	"github.com/e2b-dev/infra/packages/shared/pkg/perftrace"
)

// bodyUpload is the upload of the data objects that StartBodies runs ahead of
// Run.
type bodyUpload struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// StartBodies starts uploading the data objects of the snapshot (memfile and
// rootfs bodies and headers, snapfile) in the background and leaves the
// metadata object and the final header swap to Run, which then waits for
// them. A resume-fresh checkpoint uses it to overlap these uploads with the
// resume of the new sandbox: only the metadata object depends on the resume,
// which adds the prefetch mapping to the metafile. Only the uncompressed V3
// layout is split; StartBodies returns false otherwise, and Run uploads
// everything as before. After a true return the caller must call StopBodies
// once it no longer needs the upload, also after Run.
func (u *Upload) StartBodies(ctx context.Context) bool {
	if u.bodies != nil || u.mem.IsCompressionEnabled() || u.root.IsCompressionEnabled() || u.useV4 {
		return false
	}

	ctx = featureflags.AddToContext(ctx, featureflags.CompressUseCaseContext(u.useCase))
	ctx, cancel := context.WithCancel(ctx)
	b := &bodyUpload{cancel: cancel, done: make(chan struct{})}
	u.bodies = b
	go func() {
		defer close(b.done)
		_, end := perftrace.Phase(ctx, "upload bodies early")
		b.err = u.runV3Bodies(ctx)
		end()
	}()

	return true
}

// StopBodies cancels the upload StartBodies started and waits for it to
// return. A no-op without one, and harmless after Run has consumed it.
func (u *Upload) StopBodies() {
	if u.bodies == nil {
		return
	}

	u.bodies.cancel()
	<-u.bodies.done
}
