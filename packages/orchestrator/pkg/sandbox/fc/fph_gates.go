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
// won't reject the request even if the flag is on. Some v1.14.4 builds lack the field, so the binary is checked too.
func FCSupportsMemfd(fcVersion, fcPath string) bool {
	info, err := fcversion.New(fcVersion)
	if err != nil || !info.HasMemfd() {
		return false
	}

	return firecrackerHas(&fcMemfdSupport, fcPath, "use_memfd")
}

var fcCheckpointSupport sync.Map

// FCSupportsCheckpoints reports whether the Firecracker binary at fcPath has the checkpoint API (dirty_bitmap_path,
// save-dirty-bitmap, rollback). That build keeps the upstream version, and a stock one fails only after the pause.
// The marker is a field name, kept as a string; an endpoint name may compile into compares and leave no string.
func FCSupportsCheckpoints(fcPath string) bool {
	return firecrackerHas(&fcCheckpointSupport, fcPath, "dirty_bitmap_path")
}

var fcSyncWPSupport sync.Map

// FCSupportsSyncWP reports whether the Firecracker binary at fcPath takes use_sync_wp in a snapshot load's memory
// backend; one without it rejects the unknown field with 400 on every resume.
func FCSupportsSyncWP(fcPath string) bool {
	return firecrackerHas(&fcSyncWPSupport, fcPath, "use_sync_wp")
}
