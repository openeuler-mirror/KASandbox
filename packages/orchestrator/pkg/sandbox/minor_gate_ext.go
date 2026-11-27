package sandbox

import (
	"os"
	"strconv"
	"sync/atomic"
)

// resumesInFlight counts the sandboxes between the start of ResumeSandbox and its return.
var resumesInFlight atomic.Int64

// minorMaxStarting is how many resumes may be in flight, this one included, for a resume to
// install its pages with uffd-minor. During a burst the handlers' user space page writes queue
// behind each other and UFFDIO_COPY is faster, so those resumes copy the pages instead; the
// guest memory stays a memfd either way. It is set with E2B_UFFD_MINOR_MAX_STARTING (default 1:
// only a resume with no other one in flight uses minor faults; 0 or less removes the limit).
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
