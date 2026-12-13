package stratovirt

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAdjustStratoVirtLogLevel(t *testing.T) {
	t.Parallel()

	t.Run("restore defaults unset log level to error while preserving existing env", func(t *testing.T) {
		t.Parallel()

		base := []string{"PATH=/usr/bin", "E2B_VMM_NETNS_FD=3", "GOMAXPROCS=1"}
		got, changed := adjustStratoVirtLogLevel(base, false, false)
		assert.True(t, changed)
		assert.Equal(t, []string{"PATH=/usr/bin", "E2B_VMM_NETNS_FD=3", "GOMAXPROCS=1", "STRATOVIRT_LOG_LEVEL=error"}, got)
		assert.Equal(t, []string{"PATH=/usr/bin", "E2B_VMM_NETNS_FD=3", "GOMAXPROCS=1"}, base)
	})

	t.Run("restore treats empty log level as unset", func(t *testing.T) {
		t.Parallel()

		base := []string{"PATH=/usr/bin", "STRATOVIRT_LOG_LEVEL=  "}
		got, changed := adjustStratoVirtLogLevel(base, false, false)
		assert.True(t, changed)
		assert.Equal(t, []string{"PATH=/usr/bin", "STRATOVIRT_LOG_LEVEL=error"}, got)
	})

	t.Run("restore honors explicit operator override", func(t *testing.T) {
		t.Parallel()

		base := []string{"PATH=/usr/bin", "STRATOVIRT_LOG_LEVEL=warn"}
		got, changed := adjustStratoVirtLogLevel(base, false, false)
		assert.False(t, changed)
		assert.Equal(t, base, got)
	})

	t.Run("restore leaves log level untouched in debug mode", func(t *testing.T) {
		t.Parallel()

		base := []string{"PATH=/usr/bin"}
		got, changed := adjustStratoVirtLogLevel(base, false, true)
		assert.False(t, changed)
		assert.Equal(t, base, got)
	})

	t.Run("provisioning console raises quieter levels to info", func(t *testing.T) {
		t.Parallel()

		for _, level := range []string{"warn", "WARN", "warning", "error", "off"} {
			base := []string{"PATH=/usr/bin", "STRATOVIRT_LOG_LEVEL=" + level}
			got, changed := adjustStratoVirtLogLevel(base, true, false)
			assert.True(t, changed, "level=%s", level)
			assert.Equal(t, []string{"PATH=/usr/bin", "STRATOVIRT_LOG_LEVEL=info"}, got, "level=%s", level)
		}
	})

	t.Run("provisioning console keeps unset or verbose levels untouched", func(t *testing.T) {
		t.Parallel()

		for _, base := range [][]string{
			{"PATH=/usr/bin"},
			{"PATH=/usr/bin", "STRATOVIRT_LOG_LEVEL=info"},
			{"PATH=/usr/bin", "STRATOVIRT_LOG_LEVEL=debug"},
			{"PATH=/usr/bin", "STRATOVIRT_LOG_LEVEL=trace"},
		} {
			got, changed := adjustStratoVirtLogLevel(base, true, false)
			assert.False(t, changed)
			assert.Equal(t, base, got)
		}
	})
}
