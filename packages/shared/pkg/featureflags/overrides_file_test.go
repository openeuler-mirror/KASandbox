package featureflags

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/launchdarkly/go-sdk-common/v3/ldcontext"
	"github.com/launchdarkly/go-sdk-common/v3/ldvalue"
	"github.com/stretchr/testify/require"
)

var (
	overridesFileTestBool = NewBoolFlag("test-overrides-file-bool", true)
	overridesFileTestInt  = NewIntFlag("test-overrides-file-int", 7)
)

//nolint:paralleltest // updates the process-wide offline store
func TestOverridesFileLayer(t *testing.T) {
	if !OverridesApply() {
		t.Skip("LAUNCH_DARKLY_API_KEY is set")
	}
	c, err := NewClient()
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close(context.WithoutCancel(t.Context())) })
	ctx := t.Context()
	current := func(key string) ldvalue.Value {
		v, _ := c.ld.JSONVariation(key, ldcontext.New("test"), ldvalue.Null())

		return v
	}
	// A value set at start, as E2B_FF_OVERRIDES does.
	OverrideFlagByKey(overridesFileTestInt.Key(), ldvalue.Int(9))
	l := newOverridesLayer(current)
	l.apply(ctx, overridesRead{raw: []byte(`{"test-overrides-file-bool":false,"test-overrides-file-int":3}`)})
	require.False(t, c.BoolFlag(ctx, overridesFileTestBool))
	require.Equal(t, 3, c.IntFlag(ctx, overridesFileTestInt))
	l.apply(ctx, overridesRead{raw: []byte(`{"test-overrides-file-bool":false,"test-overrides-file-int":4}`)})
	require.Equal(t, 4, c.IntFlag(ctx, overridesFileTestInt))
	for _, bad := range []overridesRead{
		{raw: []byte(`{"test-overrides-file-bool":`)},
		{raw: []byte(`{"no-such-flag-anywhere":true}`)},
		{raw: []byte(`{"test-overrides-file-int":"many"}`)},
		{err: errors.New("permission denied")},
	} {
		l.apply(ctx, bad)
		require.False(t, c.BoolFlag(ctx, overridesFileTestBool))
		require.Equal(t, 4, c.IntFlag(ctx, overridesFileTestInt))
	}
	l.apply(ctx, overridesRead{raw: []byte(`{"test-overrides-file-bool":false}`)})
	require.Equal(t, 9, c.IntFlag(ctx, overridesFileTestInt), "the start value")
	require.False(t, c.BoolFlag(ctx, overridesFileTestBool))
	l.apply(ctx, overridesRead{})
	require.True(t, c.BoolFlag(ctx, overridesFileTestBool), "the default")
	require.Equal(t, 9, c.IntFlag(ctx, overridesFileTestInt))
}

func TestReadOverridesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	missing := readOverridesFile(filepath.Join(dir, "none.json"))
	require.NoError(t, missing.err)
	require.Nil(t, missing.raw)
	path := filepath.Join(dir, "ff.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"uffd-minor":false}`), 0o600))
	read := readOverridesFile(path)
	require.NoError(t, read.err)
	want, err := parseOverrides(read)
	require.NoError(t, err)
	require.Equal(t, ldvalue.Bool(false), want["uffd-minor"])
	empty, err := parseOverrides(overridesRead{raw: []byte(" \n")})
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestWatchOverridesFileWithoutPath(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	go func() {
		WatchOverridesFile(t.Context(), nil, "")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("WatchOverridesFile without a path did not return")
	}
}
