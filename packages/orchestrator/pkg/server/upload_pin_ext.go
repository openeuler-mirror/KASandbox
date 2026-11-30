package server

import "github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/build"

// pinUploadDiffs keeps the memfile and rootfs diffs of a snapshot build from
// the disk-pressure eviction until the returned function is called, for as
// long as its upload reads their cache files (build.PinUploads).
func pinUploadDiffs(buildID string) func() {
	if buildID == "" {
		return func() {}
	}

	return build.PinUploads(build.GetDiffStoreKey(buildID, build.Memfile), build.GetDiffStoreKey(buildID, build.Rootfs))
}
