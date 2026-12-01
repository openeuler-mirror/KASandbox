//go:build linux

package fc

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFirecrackerTakesTapFDNoticesAReplacedBinary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "firecracker")

	require.NoError(t, os.WriteFile(path, []byte("an older build"), 0o755))
	require.False(t, firecrackerTakesTapFD(path))

	// Replaced in place by a build that reads the inherited tap queue.
	require.NoError(t, os.WriteFile(path, []byte("a newer build that reads "+fcTapFDEnv), 0o755))
	require.True(t, firecrackerTakesTapFD(path))

	require.False(t, firecrackerTakesTapFD(filepath.Join(t.TempDir(), "missing")))
}

func TestFirecrackerTakesTapFDSharesOneProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "firecracker")
	require.NoError(t, os.WriteFile(path, []byte("a build that reads "+fcTapFDEnv), 0o755))

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.True(t, firecrackerTakesTapFD(path))
		}()
	}
	wg.Wait()

	entries := 0
	fcTapFDSupport.Range(func(k, _ any) bool {
		if k.(fcBinaryKey).path == path {
			entries++
		}

		return true
	})
	require.Equal(t, 1, entries)

	// A binary that cannot be read is not remembered.
	dir := t.TempDir()
	require.False(t, firecrackerTakesTapFD(dir))
	fcTapFDSupport.Range(func(k, _ any) bool {
		assert.NotEqual(t, dir, k.(fcBinaryKey).path)

		return true
	})
}

func TestFCSupportsMemfdChecksTheBinary(t *testing.T) {
	dir := t.TempDir()
	reverted := filepath.Join(dir, "reverted")
	require.NoError(t, os.WriteFile(reverted, []byte("a v1.14.4 build without the field"), 0o755))
	withMemfd := filepath.Join(dir, "memfd")
	require.NoError(t, os.WriteFile(withMemfd, []byte("a v1.14.4 build that reads use_memfd"), 0o755))

	require.False(t, FCSupportsMemfd("v1.14.4", reverted))
	require.True(t, FCSupportsMemfd("v1.14.4", withMemfd))
	require.False(t, FCSupportsMemfd("v1.14.4", filepath.Join(dir, "missing")))
}
