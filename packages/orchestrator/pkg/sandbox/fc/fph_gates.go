package fc

import (
	"sync"

	"github.com/e2b-dev/infra/packages/shared/pkg/fcversion"
)

// FCSupportsFreePageHinting reports whether the FC version exposes
// virtio-balloon free-page-hinting. Kernel-side eligibility is gated separately
// via LaunchDarkly.
func FCSupportsFreePageHinting(fcVersion string) bool {
	info, err := fcversion.New(fcVersion)
	if err != nil {
		return false
	}

	return info.HasFreePageHinting()
}

var fcMemfdSupport sync.Map

// FCSupportsMemfd reports whether the FC build accepts the use_memfd field
// on snapshot load. Combined with UseMemFdFlag in sandbox.go so an old FC
// won't reject the request even if the flag is on. The version alone does not
// tell: builds of v1.14.4 with memfd reverted are in use, so the binary at
// fcPath must also know the field.
func FCSupportsMemfd(fcVersion, fcPath string) bool {
	info, err := fcversion.New(fcVersion)
	if err != nil || !info.HasMemfd() {
		return false
	}

	return firecrackerHas(&fcMemfdSupport, fcPath, "use_memfd")
}

var fcCheckpointSupport sync.Map

// FCSupportsCheckpoints reports whether the Firecracker binary at fcPath has
// the snapshot API that sandbox-local checkpoints use: dirty_bitmap_path on
// snapshot create, PUT /snapshot/save-dirty-bitmap and PUT /snapshot/rollback.
// Only the checkpoint-enabled build has them, and it keeps the upstream version
// number, so the binary is checked. An unmodified Firecracker rejects each of
// them with 400, which is only seen once the VM has been paused.
//
// The marker is the field name, which the binary keeps as a string for its
// list of known fields. An endpoint name used only to match the request path
// may be compiled into immediate compares and not appear in the binary at all.
func FCSupportsCheckpoints(fcPath string) bool {
	return firecrackerHas(&fcCheckpointSupport, fcPath, "dirty_bitmap_path")
}

var fcSyncWPSupport sync.Map

// FCSupportsSyncWP reports whether the Firecracker binary at fcPath takes
// use_sync_wp in the memory backend of a snapshot load. The Firecracker of this
// tree does not: fc-versions patch 0001 removes it, and its MemBackendConfig
// rejects unknown fields, so a load asking for it fails with 400 on every
// resume. The field name is the marker, as for FCSupportsCheckpoints.
func FCSupportsSyncWP(fcPath string) bool {
	return firecrackerHas(&fcSyncWPSupport, fcPath, "use_sync_wp")
}
