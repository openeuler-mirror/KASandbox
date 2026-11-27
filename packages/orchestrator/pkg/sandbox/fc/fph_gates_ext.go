package fc

import (
	"sync"
)

var fcMemfdSupport sync.Map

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
