package sandbox

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/e2b-dev/infra/packages/orchestrator/internal/sandbox/uffd/userfaultfd"
)

func TestUffdStartFailure(t *testing.T) {
	t.Parallel()

	// Error chains as the page server reports them when it stops.
	readErr := fmt.Errorf("failed handling uffd: %w", fmt.Errorf("failed to handle uffd: %w",
		fmt.Errorf("%w: %w", userfaultfd.ErrSourceRead, io.ErrUnexpectedEOF)))
	assert.ErrorIs(t, uffdStartFailure(readErr), ErrSandboxDataServeFailed, "page data that cannot be read")

	vmmErr := fmt.Errorf("failed handling uffd: %w", errors.New("failed accepting firecracker connection: i/o timeout"))
	got := uffdStartFailure(vmmErr)
	assert.NotErrorIs(t, got, ErrSandboxDataServeFailed, "the VMM never connected")
	assert.ErrorIs(t, got, vmmErr)
}
