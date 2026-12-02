package featureflags

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/launchdarkly/go-sdk-common/v3/ldcontext"
	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// OverridesFileEvery is how often WatchOverridesFile reads the file.
const OverridesFileEvery = 5 * time.Second

// WatchOverridesFile applies the JSON object of flags in path on top of the start values, read again every
// OverridesFileEvery while ctx lasts (E2B_FF_OVERRIDES_FILE in docs/SWITCHES.md).
func WatchOverridesFile(ctx context.Context, c *Client, path string) {
	if path == "" {
		return
	}
	if !OverridesApply() {
		logger.L().Warn(ctx, "feature flag overrides file ignored: LAUNCH_DARKLY_API_KEY is set", zap.String("path", path))

		return
	}
	layer := newOverridesLayer(func(key string) ldvalue.Value {
		// Every flag is in the offline store from its definition on, with one value for all contexts.
		v, _ := c.ld.JSONVariation(key, ldcontext.New("orchestrator"), ldvalue.Null())

		return v
	})
	t := time.NewTicker(OverridesFileEvery)
	defer t.Stop()
	for {
		raw, err := readOverridesFile(path)
		layer.apply(ctx, raw, err)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// readOverridesFile reads the overrides file; raw is nil when the file does not exist.
func readOverridesFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	return raw, err
}

type overridesLayer struct {
	current func(key string) ldvalue.Value
	before  map[string]ldvalue.Value
	applied map[string]ldvalue.Value
	last    []byte
	lastErr string
}

func newOverridesLayer(current func(key string) ldvalue.Value) *overridesLayer {
	return &overridesLayer{current: current, before: map[string]ldvalue.Value{}, applied: map[string]ldvalue.Value{}}
}

func (l *overridesLayer) apply(ctx context.Context, raw []byte, readErr error) {
	if readErr == nil && raw != nil && bytes.Equal(raw, l.last) {
		return
	}
	var want map[string]ldvalue.Value
	err := readErr
	if err == nil {
		want, err = ParseOverrides(raw)
	}
	if err != nil {
		if msg := err.Error(); msg != l.lastErr {
			l.lastErr = msg
			logger.L().Error(ctx, "feature flag overrides file not applied", zap.Error(err))
		}

		return
	}
	l.last, l.lastErr = raw, ""
	for _, key := range slices.Sorted(maps.Keys(want)) {
		value := want[key]
		if old, ok := l.applied[key]; ok && old.Equal(value) {
			continue
		}
		if _, ok := l.before[key]; !ok {
			l.before[key] = l.current(key)
		}
		OverrideFlagByKey(key, value)
		l.applied[key] = value
		logger.L().Warn(ctx, "feature flag set by the overrides file", zap.String("flag", key), zap.String("value", value.JSONString()))
	}
	for _, key := range slices.Sorted(maps.Keys(l.applied)) {
		if _, ok := want[key]; ok {
			continue
		}
		back := l.before[key]
		OverrideFlagByKey(key, back)
		delete(l.applied, key)
		delete(l.before, key)
		logger.L().Warn(ctx, "feature flag no longer set by the overrides file", zap.String("flag", key), zap.String("value", back.JSONString()))
	}
}

// ParseOverrides parses a JSON object of flag key to value, each checked against its flag; blank is none.
func ParseOverrides(raw []byte) (map[string]ldvalue.Value, error) {
	want := map[string]ldvalue.Value{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return want, nil
	}
	if err := json.Unmarshal(raw, &want); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	for key, value := range want {
		if err := validateFlagOverride(key, value); err != nil {
			return nil, err
		}
	}

	return want, nil
}
