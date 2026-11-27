package ioutils

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteToFileFromReaderNoSyncVariants(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "metadata.json")
	require.NoError(t, WriteToFileFromReaderNoSync(path, strings.NewReader("old metadata")))

	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, []byte("old metadata"), contents)

	require.NoError(t, os.Chmod(path, 0o640))
	require.NoError(t, WriteToFileFromReaderAtomicallyNoSync(path, strings.NewReader("new metadata")))

	contents, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, []byte("new metadata"), contents)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "temporary file must not be left behind")
}
