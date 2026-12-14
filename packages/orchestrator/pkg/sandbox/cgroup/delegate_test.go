package cgroup

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsContainerMode(t *testing.T) {
	t.Setenv("ORCHESTRATOR_TYPE", "k8s")
	assert.True(t, IsContainerMode())

	t.Setenv("ORCHESTRATOR_TYPE", "systemd")
	assert.False(t, IsContainerMode())

	// Unset/empty and unknown values default to systemd mode.
	t.Setenv("ORCHESTRATOR_TYPE", "")
	assert.False(t, IsContainerMode())

	t.Setenv("ORCHESTRATOR_TYPE", "nomad")
	assert.False(t, IsContainerMode())
}
