//go:build linux

package main

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestFDTablePregrowSlots(t *testing.T) {
	t.Parallel()

	slots, err := fdTablePregrowSlots("8192")
	require.NoError(t, err)
	assert.Equal(t, 8192, slots)

	for _, raw := range []string{"", "x", "-1", "63"} {
		_, err := fdTablePregrowSlots(raw)
		assert.Error(t, err, raw)
	}
}

func fdSize(t *testing.T) int {
	t.Helper()

	f, err := os.Open("/proc/self/status")
	require.NoError(t, err)
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if rest, ok := strings.CutPrefix(scanner.Text(), "FDSize:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(rest))
			require.NoError(t, err)

			return n
		}
	}
	require.NoError(t, scanner.Err())
	t.Fatal("no FDSize in /proc/self/status")

	return 0
}

func TestGrowFDTable(t *testing.T) {
	// Not parallel: it reads and changes this process's descriptor table.
	before := fdSize(t)
	target := 4 * before
	if target < 4096 {
		target = 4096
	}

	require.NoError(t, growFDTable(target))

	assert.GreaterOrEqual(t, fdSize(t), target)

	_, err := os.Stat("/proc/self/fd/" + strconv.Itoa(target-1))
	assert.True(t, os.IsNotExist(err), "the high descriptor must be closed again")
}

func TestGrowFDTableKeepsAnOpenDescriptor(t *testing.T) {
	// Not parallel: it reads and changes this process's descriptor table.
	f, err := os.Open("/dev/null")
	require.NoError(t, err)
	defer f.Close()

	target := 4 * fdSize(t)
	if target < 4096 {
		target = 4096
	}
	high := target - 1
	require.NoError(t, unix.Dup3(int(f.Fd()), high, unix.O_CLOEXEC))
	defer unix.Close(high)

	require.Error(t, growFDTable(target))

	_, err = unix.FcntlInt(uintptr(high), unix.F_GETFD, 0)
	require.NoError(t, err, "the descriptor that was already open must still be open")
	link, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(high))
	require.NoError(t, err)
	assert.Equal(t, "/dev/null", link)
}
