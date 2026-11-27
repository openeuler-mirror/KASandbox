//go:build linux

package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/cfg"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/artifact"
	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/fc"
	"github.com/e2b-dev/infra/packages/shared/pkg/utils"
)

// The check reads the binary the sandbox was started with, resolved the same
// way as for the start.
func TestFirecrackerSupportsCheckpointsReadsTheSandboxBinary(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	install := func(version, content string) {
		versionDir := filepath.Join(dir, version, utils.TargetArch())
		require.NoError(t, os.MkdirAll(versionDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(versionDir, artifact.FirecrackerBinaryName), []byte(content), 0o755))
	}
	install("v1.14.4_stock", "a build without the checkpoint API")
	install("v1.14.4_checkpoints", "a build that takes dirty_bitmap_path")

	newSandbox := func(version string) *Sandbox {
		return &Sandbox{
			config: cfg.BuilderConfig{FirecrackerVersionsDir: dir},
			Metadata: &Metadata{
				Config: NewConfig(Config{FirecrackerConfig: fc.Config{FirecrackerVersion: version}}),
			},
		}
	}

	require.False(t, newSandbox("v1.14.4_stock").FirecrackerSupportsCheckpoints())
	require.True(t, newSandbox("v1.14.4_checkpoints").FirecrackerSupportsCheckpoints())
	require.False(t, newSandbox("v1.14.4_missing").FirecrackerSupportsCheckpoints())
}
