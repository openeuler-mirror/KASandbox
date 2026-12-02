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
		"E2B_TAP_HOLD=true",
		"E2B_FW_KEEPER_CLOSE=1",
		"E2B_FW_PER_OP_CONN=1",
		"SOCKET_WAIT_TIMEOUT_SECONDS=30s",
		"E2B_INHERIT_PREFETCH=checkpoints",
		"E2B_FC_DIRECT_HELPER=yes", // E2B_FC_PREPARE_VM is on by default
		"E2B_FC_START_RETRIES=off",
		"E2B_TAP_HOLDD=1",
		"E2B_API_KEY=secret", // not a switch, not reported
		"E2B_NBD_SKIP_FLUSHBUF=1",
		"E2B_MAX_INFLIGHT_CREATES=0", // off, needs nothing
	})
	assert.Contains(t, set, "E2B_TAP_HOLD=true")
	assert.NotContains(t, strings.Join(set, " "), "secret")
	assert.Equal(t, []string{"E2B_TAP_HOLDD"}, unknown)
	assert.ElementsMatch(t, []string{
		`E2B_TAP_HOLD="true": only 1 turns it on, so it is off`,
		"E2B_FW_KEEPER_CLOSE is on but has no effect without E2B_TAP_HOLD",
		`SOCKET_WAIT_TIMEOUT_SECONDS="30s" is not an integer: the switch keeps its default`,
		`E2B_INHERIT_PREFETCH="checkpoints" is none of checkpoint, pause, all: the switch keeps its default`,
		"E2B_NBD_SKIP_FLUSHBUF is on but has no effect without E2B_NBD_ASYNC_TEARDOWN",
	}, problems)
	_, problems, _ = checkSwitches([]string{"E2B_FC_DIRECT_HELPER=1", "E2B_FC_PREPARE_VM=off"})
	assert.Equal(t, []string{"E2B_FC_DIRECT_HELPER is on but has no effect without E2B_FC_PREPARE_VM"}, problems)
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
		if strings.HasPrefix(name, "E2B_FF_") && name != "E2B_FF_OVERRIDES_FILE" {
			continue // the E2B_FF_* variables are described in prose
		}
		assert.True(t, documented[name] || strings.Contains(doc, "`"+name+"`"), "%s is checked but not documented", name)
	}
	for name := range documented {
		_, ok := switchSpecs[name]
		assert.True(t, ok, "%s is documented but not checked", name)
	}
}
