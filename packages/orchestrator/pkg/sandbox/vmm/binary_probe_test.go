package vmm

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBinaryHasSharesOneProbe(t *testing.T) {
	t.Parallel()
	const marker = "preset-vnet-hdr"
	path := filepath.Join(t.TempDir(), "vmm")
	require.NoError(t, os.WriteFile(path, []byte("a build that supports "+marker), 0o755))
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { assert.True(t, BinaryHas(path, marker)) })
	}
	wg.Wait()
	entries := 0
	binaryMarkers.Range(func(k, _ any) bool {
		if k.(binaryMarkerKey).path == path {
			entries++
		}

		return true
	})
	require.Equal(t, 1, entries)
	// A directory passes the stat but not the read, so it is not remembered.
	dir := t.TempDir()
	require.False(t, BinaryHas(dir, marker))
	binaryMarkers.Range(func(k, _ any) bool {
		assert.NotEqual(t, dir, k.(binaryMarkerKey).path)

		return true
	})
	require.False(t, BinaryHas(filepath.Join(t.TempDir(), "missing"), marker))
	require.False(t, BinaryHas(path))

	multiPath := filepath.Join(t.TempDir(), "stratovirt")
	require.NoError(t, os.WriteFile(multiPath, []byte("preset-vnet-hdr and preset-offload"), 0o755))
	require.True(t, BinaryHas(multiPath, "preset-vnet-hdr", "preset-offload"))
	require.False(t, BinaryHas(multiPath, "preset-vnet-hdr", "missing-option"))
	multiEntries := 0
	binaryMarkers.Range(func(k, _ any) bool {
		if k.(binaryMarkerKey).path == multiPath {
			multiEntries++
		}

		return true
	})
	require.Equal(t, 2, multiEntries)
}
