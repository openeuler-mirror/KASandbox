//go:build linux

package block

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
)

// mapsLine returns the /proc/self/maps line of the mapping that starts at addr.
func mapsLine(t *testing.T, addr uintptr) string {
	t.Helper()

	f, err := os.Open("/proc/self/maps")
	require.NoError(t, err)
	defer f.Close()

	prefix := fmt.Sprintf("%x-", addr)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), prefix) {
			return sc.Text()
		}
	}
	require.NoError(t, sc.Err())

	return ""
}

// A closed cache drops its file mapping at once but keeps the address range of
// views handed out before as an inaccessible reservation, so nothing else can
// be mapped there while a view may still be read; the range is unmapped later.
//
//nolint:paralleltest // replaces the package's viewGrace
func TestCacheCloseReservesTheRangeOfItsViews(t *testing.T) {
	saved := viewGrace
	viewGrace = 100 * time.Millisecond
	t.Cleanup(func() { viewGrace = saved })

	const bs = 4096
	path := filepath.Join(t.TempDir(), "cache")
	c, err := NewCache(4*bs, bs, path, true)
	require.NoError(t, err)
	_, err = c.WriteAt(make([]byte, bs), 0)
	require.NoError(t, err)

	view, err := c.Slice(0, bs)
	require.NoError(t, err)
	addr := uintptr(unsafe.Pointer(&view[0]))
	require.Contains(t, mapsLine(t, addr), path, "the file is mapped")

	require.NoError(t, c.Close())
	_, err = c.Slice(0, bs)
	require.Error(t, err, "a closed cache hands out no view")

	line := mapsLine(t, addr)
	require.NotEmpty(t, line, "the range is still reserved")
	require.NotContains(t, line, path, "the file mapping is gone")
	require.Contains(t, line, " ---p ", "the reservation cannot be accessed")

	require.Eventually(t, func() bool { return mapsLine(t, addr) == "" || !strings.Contains(mapsLine(t, addr), " ---p ") },
		5*time.Second, 10*time.Millisecond, "the reservation is unmapped after viewGrace")
}
