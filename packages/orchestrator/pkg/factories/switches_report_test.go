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
	set, problems, unknown := checkSwitches([]string{
		"PATH=/usr/bin",
		"E2B_PAUSE_DEFER_FC_EXIT=true",
		"E2B_FW_KEEPER_CLOSE=1",
		"E2B_VMM_SLIM_MOUNT_NS=1",
		"SOCKET_WAIT_TIMEOUT_SECONDS=30s",
		"E2B_INHERIT_PREFETCH=checkpoints",
		"E2B_VMM_DIRECT_HELPER=yes", // E2B_VMM_PREPARE_VM is on by default
		"E2B_PAUSE_DEFER_FC_EXITT=1",
		"E2B_API_KEY=secret",   // not a switch, not reported
		"E2B_FW_STICKY_CONN=0", // off, needs nothing
	})
	assert.Contains(t, set, "E2B_PAUSE_DEFER_FC_EXIT=true")
	assert.NotContains(t, strings.Join(set, " "), "secret")
	assert.Equal(t, []string{"E2B_PAUSE_DEFER_FC_EXITT"}, unknown)
	assert.ElementsMatch(t, []string{
		`E2B_PAUSE_DEFER_FC_EXIT="true": only 1 turns it on, so it is off`,
		"E2B_FW_KEEPER_CLOSE is on but has no effect without E2B_PAUSE_DEFER_FC_EXIT",
		`SOCKET_WAIT_TIMEOUT_SECONDS="30s" is not an integer: the switch keeps its default`,
		`E2B_INHERIT_PREFETCH="checkpoints" is none of checkpoint, pause, all: the switch keeps its default`,
	}, problems)
	_, problems, _ = checkSwitches([]string{
		"E2B_VMM_DIRECT_HELPER=1", "E2B_VMM_PREPARE_VM=off", "E2B_PAUSE_DEFER_FC_EXIT=1", "E2B_FW_STICKY_CONN=1",
	})
	assert.ElementsMatch(t, []string{
		"E2B_VMM_DIRECT_HELPER is on but has no effect without E2B_VMM_PREPARE_VM",
		"E2B_PAUSE_DEFER_FC_EXIT is on but has no effect without E2B_NBD_ASYNC_TEARDOWN",
		"E2B_FW_STICKY_CONN is on but has no effect without E2B_VMM_SLIM_MOUNT_NS",
	}, problems)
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
