package featureflags

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/launchdarkly/go-sdk-common/v3/ldcontext"
	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"go.uber.org/zap"

	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
)

// OverridesFileEvery is how often WatchOverridesFile reads the file.
const OverridesFileEvery = 5 * time.Second

// WatchOverridesFile applies, while ctx lasts, the flags of the JSON object in
// path on top of those set at start (E2B_FF_OVERRIDES and the E2B_FF_*
// variables), read again every OverridesFileEvery, so that an operator can
// turn a feature off on a running node without a restart, for example with
// {"uffd-minor":false,"memfd-export-skip-unchanged":false}. A key removed from
// the file, or the whole file removed, gives the flag back the value it had
// before the file set it. A file that does not parse, or sets an unknown flag
// or a value of the wrong type, is logged as an error and changes nothing.
// Like E2B_FF_OVERRIDES it only applies without LAUNCH_DARKLY_API_KEY; with
// it, the file is ignored and that is logged once.
func WatchOverridesFile(ctx context.Context, c *Client, path string) {
	if path == "" {
		return
	}
	if !OverridesApply() {
		logger.L().Warn(ctx, "feature flag overrides file ignored: LAUNCH_DARKLY_API_KEY is set", zap.String("path", path))

		return
	}

	layer := newOverridesLayer(func(key string) ldvalue.Value {
		// Every flag is in the offline store from its definition on, and
		// its value there is the same for every context.
		v, _ := c.ld.JSONVariation(key, ldcontext.New("orchestrator"), ldvalue.Null())

		return v
	})
	t := time.NewTicker(OverridesFileEvery)
	defer t.Stop()
	for {
		layer.apply(ctx, readOverridesFile(path))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// overridesRead is one read of the overrides file: its raw content, nil when
// the file does not exist, or the error that keeps it from being used.
type overridesRead struct {
	raw []byte
	err error
}

func readOverridesFile(path string) overridesRead {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return overridesRead{}
	}

	return overridesRead{raw: raw, err: err}
}

// overridesLayer is what the file set: for each key, the value it had before.
type overridesLayer struct {
	mu      sync.Mutex
	current func(key string) ldvalue.Value
	before  map[string]ldvalue.Value
	applied map[string]ldvalue.Value
	last    []byte
	lastErr string
}

func newOverridesLayer(current func(key string) ldvalue.Value) *overridesLayer {
	return &overridesLayer{current: current, before: map[string]ldvalue.Value{}, applied: map[string]ldvalue.Value{}}
}

func (l *overridesLayer) apply(ctx context.Context, read overridesRead) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if read.err == nil && read.raw != nil && bytes.Equal(read.raw, l.last) {
		return
	}
	want, err := parseOverrides(read)
	if err != nil {
		if msg := err.Error(); msg != l.lastErr {
			l.lastErr = msg
			logger.L().Error(ctx, "feature flag overrides file not applied", zap.Error(err))
		}

		return
	}
	l.last, l.lastErr = read.raw, ""

	for _, key := range sortedKeys(want) {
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
	for _, key := range sortedKeys(l.applied) {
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

func parseOverrides(read overridesRead) (map[string]ldvalue.Value, error) {
	if read.err != nil {
		return nil, read.err
	}
	want := map[string]ldvalue.Value{}
	if len(bytes.TrimSpace(read.raw)) == 0 {
		return want, nil
	}
	if err := json.Unmarshal(read.raw, &want); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	for key, value := range want {
		if err := ValidateFlagOverride(key, value); err != nil {
			return nil, err
		}
	}

	return want, nil
}

func sortedKeys(m map[string]ldvalue.Value) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	return keys
}
