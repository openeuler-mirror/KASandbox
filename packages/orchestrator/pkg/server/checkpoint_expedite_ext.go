package server

import "os"

// E2B_CHECKPOINT_EXPEDITE_EXPORT=1 lets a checkpoint that resumes a fresh sandbox from its new snapshot tell
// the memory export of that snapshot that the resume waits for it. The background comparison of unchanged
// blocks of that export then stops queueing for the slots it shares with the exports of other pauses
// (E2B_SKIP_UNCHANGED_MAX_BLOCKS): the resume cannot start before the comparison has produced the diff header,
// so with many checkpoints at once the bound would hold every resume behind the comparisons of all the
// others. Pauses keep the bound, as nothing waits for their exports. Off by default.
var checkpointExpediteExport = os.Getenv("E2B_CHECKPOINT_EXPEDITE_EXPORT") == "1"
