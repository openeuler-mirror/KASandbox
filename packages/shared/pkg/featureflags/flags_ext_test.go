package featureflags

import (
	"testing"

	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"github.com/stretchr/testify/require"
)

func TestValidateFlagOverride(t *testing.T) {
	t.Parallel()

	require.NoError(t, ValidateFlagOverride(UseMemFdFlag.Key(), ldvalue.Bool(true)))
	require.NoError(t, ValidateFlagOverride(MemoryPrefetchMaxFetchWorkers.Key(), ldvalue.Int(8)))
	require.NoError(t, ValidateFlagOverride(ResumePrefetchSourceFlag.Key(), ldvalue.String("memfd")))
	require.NoError(t, ValidateFlagOverride(CleanNFSCache.Key(), ldvalue.FromJSONMarshal(map[string]int{"a": 1})))

	require.ErrorContains(t, ValidateFlagOverride("use-memfdd", ldvalue.Bool(true)), "unknown flag")
	require.ErrorContains(t, ValidateFlagOverride(UseMemFdFlag.Key(), ldvalue.String("true")), "takes a bool")
	require.ErrorContains(t, ValidateFlagOverride(MemoryPrefetchMaxFetchWorkers.Key(), ldvalue.Float64(1.5)), "takes an integer")
	require.ErrorContains(t, ValidateFlagOverride(ResumePrefetchSourceFlag.Key(), ldvalue.Int(1)), "takes a string")
}
