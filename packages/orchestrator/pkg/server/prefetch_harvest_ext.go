package server

import (
	"os"
	"strconv"

	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// E2B_HARVEST_MAX_CONCURRENT=N (N>0) gives the prefetch harvest after a pause a
// semaphore of its own, at most N at once, instead of taking the starting slots
// of real starts. A harvest's throwaway resume holds its starting slot from the
// start until it is stopped, so the resumes right after 100 concurrent pauses
// used to queue behind this batch of throwaway resumes.
var harvestSem = func() *utils.AdjustableSemaphore {
	n, err := strconv.Atoi(os.Getenv("E2B_HARVEST_MAX_CONCURRENT"))
	if err != nil || n <= 0 {
		return nil
	}

	sem, err := utils.NewAdjustableSemaphore(int64(n))
	if err != nil {
		return nil
	}

	return sem
}()

// E2B_HARVEST_RELEASE_BEFORE_REAP=1 gives the start slot back once the trace
// is collected, before the throwaway is stopped. Stopping waits for
// Firecracker to exit, which on a busy node now and then takes seconds when
// many exits wait on the same RCU grace periods; holding the slot through it
// lets a burst of harvests block every real start behind their teardown.
var harvestReleaseBeforeReap = os.Getenv("E2B_HARVEST_RELEASE_BEFORE_REAP") == "1"
