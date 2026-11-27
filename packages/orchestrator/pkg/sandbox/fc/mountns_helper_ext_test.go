//go:build linux

package fc

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
)

func TestBuildStartCommandFallsBackWhenTheHelperDoesNotRun(t *testing.T) {
	config, err := cfg.ParseBuilder()
	require.NoError(t, err)
	// Runs, but is not the helper: the script then uses ip netns exec, which
	// needs the host mount table rather than the pinned namespace.
	helper := filepath.Join(t.TempDir(), "fc-netns-exec")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	config.FirecrackerNetnsExecHelper = helper

	ctx := context.Background()
	cmd, done := buildStartCommand(ctx, ctx, config, "true", nil, true, []string{helper, "--prepare-vm"}, "/fc/firecracker")
	defer done()

	require.Equal(t, []string{"unshare", "-m", "--", "bash", "-c", "true"}, cmd.Args)
}
