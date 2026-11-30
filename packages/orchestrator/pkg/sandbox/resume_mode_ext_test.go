package sandbox

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestResumeMemoryMode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		memfd, wantMinor, minor bool
		privateBecause          string
		mode, reason            string
	}{
		{true, true, true, "flags", "memfd-minor", ""},
		{true, true, false, "flags", "memfd-copy", "minor-busy"},
		{true, false, false, "flags", "memfd-copy", "flags"},
		{false, false, false, "flags", "private", "flags"},
		{false, false, false, "kernel", "private", "kernel"},
		{false, true, false, "firecracker", "private", "firecracker"},
	} {
		mode, reason := resumeMemoryMode(tc.memfd, tc.wantMinor, tc.minor, tc.privateBecause)
		assert.Equal(t, tc.mode, mode, "%+v", tc)
		assert.Equal(t, tc.reason, reason, "%+v", tc)
	}
}
