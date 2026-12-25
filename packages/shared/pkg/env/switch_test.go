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

func TestSwitchValueFallsBackToFormerName(t *testing.T) {
	t.Setenv("E2B_FC_SPAWNER", "4")
	t.Setenv("E2B_VMM_SPAWNER", "")
	assert.Equal(t, "4", SwitchValue("E2B_VMM_SPAWNER"), "empty new name: the former one is read")
	t.Setenv("E2B_VMM_SPAWNER", "2")
	assert.Equal(t, "2", SwitchValue("E2B_VMM_SPAWNER"), "the new name wins")
	t.Setenv("E2B_FC_SLIM_MOUNT_NS", "1")
	assert.True(t, SwitchOn("E2B_VMM_SLIM_MOUNT_NS"))
	t.Setenv("E2B_FC_SETPGID", "1")
	assert.True(t, SwitchOn("E2B_VMM_SETPGID"))
	t.Setenv("E2B_PAUSE_DEFER_FC_EXIT", "1")
	assert.True(t, SwitchOn("E2B_PAUSE_DEFER_VMM_EXIT"))
	assert.Equal(t, "", SwitchValue("E2B_NBD_ASYNC_TEARDOWN"), "a switch that was not renamed has no former name")
}
