package sandbox

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMinorAllowed(t *testing.T) {
	saved := minorMaxStarting
	t.Cleanup(func() { minorMaxStarting = saved })

	minorMaxStarting = 1
	assert.True(t, minorAllowed(1), "a lone resume uses minor faults")
	assert.False(t, minorAllowed(2), "a resume with another one in flight copies")

	minorMaxStarting = 4
	assert.True(t, minorAllowed(4))
	assert.False(t, minorAllowed(5))

	minorMaxStarting = 0
	assert.True(t, minorAllowed(100), "0 removes the limit")
}
