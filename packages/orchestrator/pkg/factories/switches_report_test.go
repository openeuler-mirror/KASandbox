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
	set, problems, unknown, removed := checkSwitches([]string{
		"PATH=/usr/bin",
		"E2B_CACHE_META_SKIP_FSYNC=true",
		"SOCKET_WAIT_TIMEOUT_SECONDS=30s",
		"E2B_CACHE_META_SKIP_FSYNCC=1",
		"E2B_API_KEY=secret", // not a switch, not reported
		"E2B_FS_STORE_LINK=ture",
		"E2B_SLOT_DISABLE_IPV6=",   // empty: the default, as a rendered template leaves it
		"E2B_INPLACE_CHECKPOINT= ", // likewise
	})
	assert.Contains(t, set, "E2B_CACHE_META_SKIP_FSYNC=true")
	assert.NotContains(t, strings.Join(set, " "), "secret")
	assert.NotContains(t, strings.Join(set, " "), "E2B_SLOT_DISABLE_IPV6")
	assert.NotContains(t, strings.Join(set, " "), "E2B_INPLACE_CHECKPOINT")
	assert.Equal(t, []string{"E2B_CACHE_META_SKIP_FSYNCC"}, unknown)
	assert.ElementsMatch(t, []string{
		`E2B_FS_STORE_LINK="ture" is neither true nor false, so it is off`,
		`SOCKET_WAIT_TIMEOUT_SECONDS="30s" is not an integer: the switch keeps its default`,
	}, problems)
	assert.Empty(t, removed)
}

func TestCheckSwitchesReportsRemoved(t *testing.T) {
	t.Parallel()
	set, problems, unknown, removed := checkSwitches([]string{
		"E2B_FC_SPAWNER=4",
		"E2B_SLOT_DISABLE_IPV6=1",
		"E2B_PAUSE_DEFER_FC_EXIT=true",
		"E2B_FC_SLIM_MOUNT_NS=1",
		"E2B_FC_PREPARE_VM=", // empty: nothing to report
		"E2B_VMM_PREPARE_VM=off",
		"MAX_STARTING_INSTANCES_SCOPE=create",
	})
	assert.Empty(t, unknown)
	assert.Equal(t, []string{
		"E2B_FC_SLIM_MOUNT_NS=1 is ignored: the switch was removed, see docs/SWITCHES.md",
		"E2B_FC_SPAWNER=4 is ignored: the switch was removed, see docs/SWITCHES.md",
		"E2B_PAUSE_DEFER_FC_EXIT=true is ignored: the switch was removed, see docs/SWITCHES.md",
		"E2B_VMM_PREPARE_VM=off is ignored: the switch was removed, see docs/SWITCHES.md",
		"MAX_STARTING_INSTANCES_SCOPE=create is ignored: the switch was removed, see docs/SWITCHES.md",
	}, removed)
	assert.Equal(t, []string{"E2B_SLOT_DISABLE_IPV6=1"}, set)
	assert.Empty(t, problems)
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
	for _, name := range removedSwitches {
		assert.True(t, strings.Contains(doc, "`"+name+"`"), "%s was removed without a word in SWITCHES.md", name)
		assert.NotContains(t, switchSpecs, name)
	}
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
