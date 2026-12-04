package main

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func fdTableSize(t *testing.T) int {
	t.Helper()

	data, err := os.ReadFile("/proc/self/status")
	require.NoError(t, err)

	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "FDSize:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			require.NoError(t, err)

			return n
		}
	}
	t.Fatal("FDSize not found in /proc/self/status")

	return 0
}

func TestPresizeFDTable(t *testing.T) {
	n, err := presizeFDTable()
	require.NoError(t, err)
	require.Positive(t, n)
	require.GreaterOrEqual(t, fdTableSize(t), n)

	// The probe descriptor is closed again: the next open gets a low number.
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer f.Close()
	require.Less(t, int(f.Fd()), n-1)
}
