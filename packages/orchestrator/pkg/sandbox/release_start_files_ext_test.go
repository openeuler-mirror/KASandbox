package sandbox

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
)

// The Firecracker process is the one with start files to release.
var _ interface{ ReleaseStartFiles() } = (*fc.Process)(nil)

type startFilesProcess struct{ released int }

func (p *startFilesProcess) ReleaseStartFiles() { p.released++ }

func TestReleaseStartFiles(t *testing.T) {
	t.Parallel()

	p := &startFilesProcess{}
	releaseStartFiles(p)
	require.Equal(t, 1, p.released)

	// A process without start files: nothing to do.
	releaseStartFiles(struct{}{})
}
