package sandbox

import "os"

// E2B_INPLACE_SKIP_UNCHANGED=1 applies memfd-export-skip-unchanged to the in-place (keep-memfd-open)
// export too. Without sync WP the in-place dirty set is cumulative over the FC lifetime (see
// applyInPlaceExportUnion), so every checkpoint re-exports all pages written since the template
// was loaded. Every in-place diff parents the original template, and the VM stays paused for the
// whole synchronous copy, so the blocks that still match the template can be left out safely: the
// union is recorded before the skip, so a skipped block is compared again on the next checkpoint.
// The copy is what the guest waits on in a synchronous in-place checkpoint, so fewer blocks means
// a shorter freeze.
var inPlaceSkipUnchanged = os.Getenv("E2B_INPLACE_SKIP_UNCHANGED") == "1"

// E2B_INPLACE_SPLICE_UNBOUNDED=1 lets the synchronous export of an in-place checkpoint splice even
// above E2B_MEMFD_COPY_SPLICE_MAX. On that path the guest stays frozen until the copy ends, while a
// pause export runs in the background; at 100 concurrent checkpoints the cap of 10 otherwise sends
// 90 frozen exports to pwrite, which on 950 moves 2.8 GB/s against 12.8 GB/s for splice.
var inPlaceSpliceUnbounded = os.Getenv("E2B_INPLACE_SPLICE_UNBOUNDED") == "1"
