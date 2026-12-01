package server

import "os"

// E2B_INPLACE_CHECKPOINT=1 takes the in-place checkpoint (pause, snapshot, resume the same FC) even
// without use_sync_wp and on an FC whose release contract predates the feature, as long as the
// memory export is synchronous (defer-memory-export off). The in-place-checkpoint flag only gates
// the use_sync_wp path and is not consulted here. processMemorySnapshot only defers the export for
// a use_sync_wp sandbox, so a forced checkpoint stays synchronous even if defer-memory-export
// flips on between the two reads.
//
// Neither gate is needed on that path. Without sync WP the dirty set comes from FC's pagemap RPC as
// for any pause, and applyInPlaceExportUnion makes every export of the FC lifetime cumulative over
// the original template, so a repeated checkpoint is complete (it may carry pages that did not
// change since the previous one). The FC version gate covers the balloon free-page-reporting pause
// API, which only the deferred CoW export uses; the in-place resume itself is the plain
// PATCH /vm Resumed.
//
// A forced in-place checkpoint also skips the start slot: it starts no VM, and holding a slot through
// the synchronous export would make the last checkpoints of a burst queue behind the first ones.
// On 950 this removes the whole resume-fresh half of a checkpoint (new FC launch, snapshot load,
// envd wait, old FC exit), which is where the box loses to 9654 at 100 concurrent snapshots.
var inPlaceCheckpointForced = os.Getenv("E2B_INPLACE_CHECKPOINT") == "1"
