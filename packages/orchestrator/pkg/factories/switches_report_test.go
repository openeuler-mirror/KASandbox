package factories

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckSwitches(t *testing.T) {
	t.Parallel()
	set, problems, unknown, renamed := checkSwitches([]string{
		"PATH=/usr/bin",
		"E2B_PAUSE_DEFER_VMM_EXIT=true",
		"E2B_FW_KEEPER_CLOSE=1",
		"E2B_VMM_SLIM_MOUNT_NS=1",
		"SOCKET_WAIT_TIMEOUT_SECONDS=30s",
		"E2B_INHERIT_PREFETCH=checkpoints",
		"E2B_VMM_DIRECT_HELPER=yes", // E2B_VMM_PREPARE_VM is on by default
		"E2B_PAUSE_DEFER_VMM_EXITT=1",
		"E2B_API_KEY=secret",   // not a switch, not reported
		"E2B_FW_STICKY_CONN=0", // off, needs nothing
		"E2B_NBD_FAIL_FAST=ture",
		"E2B_NBD_WRITE_BUF_POOL=",        // empty: the default, as a rendered template leaves it
		"MAX_STARTING_INSTANCES_SCOPE= ", // likewise
	})
	assert.Contains(t, set, "E2B_PAUSE_DEFER_VMM_EXIT=true")
	assert.NotContains(t, strings.Join(set, " "), "secret")
	assert.NotContains(t, strings.Join(set, " "), "E2B_NBD_WRITE_BUF_POOL")
	assert.NotContains(t, strings.Join(set, " "), "MAX_STARTING_INSTANCES_SCOPE")
	assert.Equal(t, []string{"E2B_PAUSE_DEFER_VMM_EXITT"}, unknown)
	assert.ElementsMatch(t, []string{
		`E2B_NBD_FAIL_FAST="ture" is neither true nor false, so it is off`,
		// true turns it on, and E2B_FW_KEEPER_CLOSE then has both switches it needs.
		"E2B_PAUSE_DEFER_VMM_EXIT is on but has no effect without E2B_NBD_ASYNC_TEARDOWN",
		`SOCKET_WAIT_TIMEOUT_SECONDS="30s" is not an integer: the switch keeps its default`,
		`E2B_INHERIT_PREFETCH="checkpoints" is none of checkpoint, pause, all: the switch keeps its default`,
	}, problems)
	assert.Empty(t, renamed)
	_, problems, _, _ = checkSwitches([]string{
		"E2B_VMM_DIRECT_HELPER=1", "E2B_VMM_PREPARE_VM=off", "E2B_PAUSE_DEFER_VMM_EXIT=1", "E2B_FW_STICKY_CONN=1",
	})
	assert.ElementsMatch(t, []string{
		"E2B_VMM_DIRECT_HELPER is on but has no effect without E2B_VMM_PREPARE_VM",
		"E2B_PAUSE_DEFER_VMM_EXIT is on but has no effect without E2B_NBD_ASYNC_TEARDOWN",
		"E2B_FW_STICKY_CONN is on but has no effect without E2B_VMM_SLIM_MOUNT_NS",
	}, problems)
}

func TestCheckSwitchesReadsFormerNames(t *testing.T) {
	t.Parallel()
	set, problems, unknown, renamed := checkSwitches([]string{
		"E2B_FC_SPAWNER=4",       // read as E2B_VMM_SPAWNER
		"E2B_FC_SETPGID=1",       // read as E2B_VMM_SETPGID
		"E2B_FC_SLIM_MOUNT_NS=1", // read as E2B_VMM_SLIM_MOUNT_NS, which E2B_FW_STICKY_CONN needs
		"E2B_FW_STICKY_CONN=true",
		"E2B_PAUSE_DEFER_FC_EXIT=true", // read as E2B_PAUSE_DEFER_VMM_EXIT, which needs E2B_NBD_ASYNC_TEARDOWN
		"E2B_NBD_ASYNC_TEARDOWN=true",
		"E2B_FC_EXIT_NETPOLL=ture", // read, and its value checked, as E2B_VMM_EXIT_NETPOLL
		"E2B_FC_DIRECT_HELPER=1",   // ignored: the new name is set
		"E2B_VMM_DIRECT_HELPER=false",
		"E2B_FC_PREPARE_VM=", // empty: nothing to read
	})
	assert.Empty(t, unknown)
	assert.Equal(t, []string{
		"E2B_FC_DIRECT_HELPER is ignored: E2B_VMM_DIRECT_HELPER is set",
		"E2B_FC_EXIT_NETPOLL is read as E2B_VMM_EXIT_NETPOLL; rename it",
		"E2B_FC_SETPGID is read as E2B_VMM_SETPGID; rename it",
		"E2B_FC_SLIM_MOUNT_NS is read as E2B_VMM_SLIM_MOUNT_NS; rename it",
		"E2B_FC_SPAWNER is read as E2B_VMM_SPAWNER; rename it",
		"E2B_PAUSE_DEFER_FC_EXIT is read as E2B_PAUSE_DEFER_VMM_EXIT; rename it",
	}, renamed)
	assert.Contains(t, set, "E2B_VMM_SPAWNER=4")
	assert.Contains(t, set, "E2B_VMM_SETPGID=1")
	assert.Contains(t, set, "E2B_PAUSE_DEFER_VMM_EXIT=true")
	assert.Contains(t, set, "E2B_VMM_DIRECT_HELPER=false")
	assert.Equal(t, []string{`E2B_VMM_EXIT_NETPOLL="ture" is neither true nor false, so it is off`}, problems)
}

func TestSwitchOnTakesTrueAndOne(t *testing.T) {
	t.Parallel()
	for value, on := range map[string]bool{
		"true": true, "TRUE": true, " true ": true, "1": true, "yes": true, "on": true,
		"false": false, "0": false, "": false, "off": false, "ture": false, "2": false,
	} {
		assert.Equal(t, on, switchOn("E2B_VMM_SETPGID", value), "E2B_VMM_SETPGID=%q", value)
		assert.Equal(t, on, switchOn("E2B_VMM_DIRECT_HELPER", value), "E2B_VMM_DIRECT_HELPER=%q", value)
	}
}

func TestSwitchTableMatchesTheDocs(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docs", "SWITCHES.md"))
	require.NoError(t, err)
	// What the orchestrator sets for its helpers and Firecracker is no switch.
	doc, _, _ := strings.Cut(string(raw), "## Set by the orchestrator")
	documented := map[string]bool{}
	row := regexp.MustCompile("(?m)^\\| `([A-Z][A-Z0-9_]+)`")
	for _, m := range row.FindAllStringSubmatch(doc, -1) {
		documented[m[1]] = true
	}
	require.NotEmpty(t, documented)
	for name := range switchSpecs {
		if strings.HasPrefix(name, "E2B_FF_") {
			continue // the E2B_FF_* variables are described in prose
		}
		assert.True(t, documented[name] || strings.Contains(doc, "`"+name+"`"), "%s is checked but not documented", name)
	}
	for name := range documented {
		_, ok := switchSpecs[name]
		assert.True(t, ok, "%s is documented but not checked", name)
	}
}
