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
