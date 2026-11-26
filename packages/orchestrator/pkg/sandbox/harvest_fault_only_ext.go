//go:build linux

package sandbox

import "os"

// E2B_HARVEST_FAULT_ONLY=1 resumes the throwaway of the pause-resume prefetch
// harvest without copying the init trace into its memory. Its guest then
// faults in every block it touches on its way through envd /init, and the
// harvested trace, the init trace of the next resume, holds exactly those
// blocks in the order the guest first touched them.
//
// With the prefetch running, the throwaway records a block the prefetch
// installed before the guest got to it as prefetched (a uffd handler sees no
// access to an installed page), so the trace keeps every block of the previous
// trace whether the guest needs it before envd or not, and the next resume
// copies all of them before envd answers. At 100 concurrent resumes the copies
// of all resumes share one copy capacity, so every block left out of the init
// trace is one copy less ahead of the guests still waiting for envd; what the
// guest touches later it faults in after the resume returned.
//
// The last-cycle diff is still fetched for the throwaway: it only warms the
// cache and is not recorded.
var harvestFaultOnly = os.Getenv("E2B_HARVEST_FAULT_ONLY") == "1"

// copiesPrefetchLists reports whether a resume with these options copies
// prefetch lists into guest memory: every resume but the harvest's throwaway
// under E2B_HARVEST_FAULT_ONLY.
func (o *resumeOptions) copiesPrefetchLists() bool {
	return !harvestFaultOnly || !o.skipLiveRegistration
}
