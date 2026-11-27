//go:build linux

package main

import (
	"encoding/json"
	"log"
	"os"

	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"

	"github.com/e2b-dev/infra/packages/shared/pkg/featureflags"
)

// applyFlagOverridesFromEnv applies E2B_FF_OVERRIDES after the other test overrides.
func applyFlagOverridesFromEnv() {
	// E2B_FF_OVERRIDES sets any flag by key, applied last, e.g.
	// {"use-memfd":true,"memory-prefetch-coalesce-max-mb":8}.
	if raw := os.Getenv("E2B_FF_OVERRIDES"); raw != "" {
		var overrides map[string]ldvalue.Value
		if err := json.Unmarshal([]byte(raw), &overrides); err != nil {
			log.Fatalf("invalid E2B_FF_OVERRIDES: %v", err)
		}
		for key, value := range overrides {
			if err := featureflags.ValidateFlagOverride(key, value); err != nil {
				log.Fatalf("invalid E2B_FF_OVERRIDES: %v", err)
			}
		}
		if !featureflags.OverridesApply() {
			log.Printf("E2B_FF_OVERRIDES ignored: LAUNCH_DARKLY_API_KEY is set")
		}
		for key, value := range overrides {
			featureflags.OverrideFlagByKey(key, value)
			if featureflags.OverridesApply() {
				log.Printf("feature flag override: %s=%s", key, value.JSONString())
			}
		}
	}
}
