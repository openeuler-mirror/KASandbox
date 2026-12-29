package env

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSwitchValueOn(t *testing.T) {
	t.Parallel()
	for value, on := range map[string]bool{
		"true": true, "True": true, "TRUE": true, " true\t": true, "1": true, " 1 ": true, "1\r": true,
		"yes": true, "on": true,
		"false": false, "0": false, "": false, " ": false, "no": false, "off": false,
		"ture": false, "2": false, "enabled": false,
	} {
		assert.Equal(t, on, SwitchValueOn(value), "%q", value)
	}
}

func TestSwitchOn(t *testing.T) {
	t.Setenv("E2B_TEST_SWITCH_ON", "true")
	assert.True(t, SwitchOn("E2B_TEST_SWITCH_ON"))
	t.Setenv("E2B_TEST_SWITCH_ON", "false")
	assert.False(t, SwitchOn("E2B_TEST_SWITCH_ON"))
	assert.False(t, SwitchOn("E2B_TEST_SWITCH_UNSET"))
}
