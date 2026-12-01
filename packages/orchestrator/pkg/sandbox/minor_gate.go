package sandbox

import (
	"os"
	"strconv"
	"sync/atomic"
)

// resumesInFlight counts the sandboxes between the start of ResumeSandbox and its return.
var resumesInFlight atomic.Int64

// minorMaxStarting (E2B_UFFD_MINOR_MAX_STARTING) is how many resumes may be in flight for one to use uffd-minor:
// during a burst the handlers' page writes queue behind each other and UFFDIO_COPY is faster.
var minorMaxStarting = minorMaxStartingFromEnv()

func minorMaxStartingFromEnv() int64 {
	v, err := strconv.ParseInt(os.Getenv("E2B_UFFD_MINOR_MAX_STARTING"), 10, 64)
	if err != nil {
		return 1
	}

	return v
}

// minorAllowed reports whether a resume that saw starting resumes in flight may use uffd-minor.
func minorAllowed(starting int64) bool {
	return minorMaxStarting <= 0 || starting <= minorMaxStarting
}
