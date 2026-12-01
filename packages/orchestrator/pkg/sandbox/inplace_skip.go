package sandbox

import "os"

// E2B_INPLACE_SKIP_UNCHANGED=1 applies memfd-export-skip-unchanged to the in-place export. Safe as every in-place diff
// parents the template and the union is recorded before the skip, so a skipped block is compared again next time.
var inPlaceSkipUnchanged = os.Getenv("E2B_INPLACE_SKIP_UNCHANGED") == "1"

// E2B_INPLACE_SPLICE_UNBOUNDED=1 lets the synchronous in-place export splice above E2B_MEMFD_COPY_SPLICE_MAX.
var inPlaceSpliceUnbounded = os.Getenv("E2B_INPLACE_SPLICE_UNBOUNDED") == "1"
