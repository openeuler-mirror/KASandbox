package server

import "os"

// E2B_INPLACE_CHECKPOINT=1 forces the in-place checkpoint (pause, synchronous export, resume the same FC). Without
// sync WP the dirty set comes from the pagemap RPC and applyInPlaceExportUnion keeps the exports cumulative, so each
// is complete; the FC version gate only covers the deferred export's balloon pause API. processMemorySnapshot defers
// only use_sync_wp exports, so a forced one stays synchronous even if defer-memory-export flips between the reads.
// It takes no start slot: one held through the export would queue a burst's last checkpoints behind the first.
var inPlaceCheckpointForced = os.Getenv("E2B_INPLACE_CHECKPOINT") == "1"
