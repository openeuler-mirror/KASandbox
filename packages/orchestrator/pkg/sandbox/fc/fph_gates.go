package fc

import (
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

// FCSupportsMemfd reports whether the FC build accepts the use_memfd field
// on snapshot load. Combined with UseMemFdFlag in sandbox.go so an old FC
// won't reject the request even if the flag is on. Some v1.14.4 builds lack the field, so the binary is checked too;
// others also register the memfd for minor faults (uffd_minor in the handshake), which the uffd handler does not serve.
func FCSupportsMemfd(fcVersion, fcPath string) bool {
	info, err := fcversion.New(fcVersion)
	if err != nil || !info.HasMemfd() {
		return false
	}

	return firecrackerHas(fcPath, "use_memfd") && !firecrackerHas(fcPath, "uffd_minor")
}

// FCSupportsCheckpoints reports whether the Firecracker binary at fcPath has the checkpoint API; its version does not
// tell. The marker is a field name: an endpoint name may compile into compares and leave no string.
func FCSupportsCheckpoints(fcPath string) bool {
	return firecrackerHas(fcPath, "dirty_bitmap_path")
}

// FCSupportsSyncWP reports whether the binary at fcPath takes use_sync_wp; one without it fails every resume with 400.
func FCSupportsSyncWP(fcPath string) bool {
	return firecrackerHas(fcPath, "use_sync_wp")
}
