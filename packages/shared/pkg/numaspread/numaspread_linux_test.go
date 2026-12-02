package numaspread

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func usePlacement(t *testing.T, p *placement) {
	t.Helper()
	setupOnce.Do(func() {})
	prev := active
	active = p
	t.Cleanup(func() { active = prev })
}

func busyOf(nodes ...int) map[int]*atomic.Int32 {
	m := make(map[int]*atomic.Int32)
	for _, n := range nodes {
		m[n] = new(atomic.Int32)
	}

	return m
}

// twoNodes activates nodes 0 and 1, both on CPU 0; node 0 exists on every Linux host.
func twoNodes(t *testing.T) *placement {
	t.Helper()
	var one unix.CPUSet
	one.Set(0)
	p := &placement{nodes: []int{0, 1}, cpus: map[int]*unix.CPUSet{0: &one, 1: &one}, busy: busyOf(0, 1)}
	usePlacement(t, p)

	return p
}

func home(node int) context.Context {
	return Home{node: node, set: true}.With(context.Background())
}

func affinity(t *testing.T) unix.CPUSet {
	t.Helper()
	var set unix.CPUSet
	assert.NoError(t, unix.SchedGetaffinity(0, &set))

	return set
}

func mempolicy(t *testing.T) (int, uint64) {
	t.Helper()
	var mode int32
	var mask uint64
	_, _, errno := unix.Syscall6(unix.SYS_GET_MEMPOLICY, uintptr(unsafe.Pointer(&mode)), uintptr(unsafe.Pointer(&mask)), 65, 0, 0, 0)
	assert.Zero(t, errno)

	return int(mode), mask
}

// onLockedThread runs f on one thread, so f reads the affinity and policy of the thread Pin or Prefer changed.
func onLockedThread(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		f()
	}()
	<-done
}

func writeNode(t *testing.T, root string, node, cpulist string) {
	t.Helper()
	dir := filepath.Join(root, "node"+node)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cpulist"), []byte(cpulist+"\n"), 0o644))
}

func TestLoadKeepsNodesWithAllowedCPUs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeNode(t, root, "0", "0-1")
	writeNode(t, root, "1", "2-3")
	writeNode(t, root, "2", "4-5")
	writeNode(t, root, "10", "6")
	require.NoError(t, os.WriteFile(filepath.Join(root, "online"), []byte("0-2,10\n"), 0o644))
	var allowed unix.CPUSet
	for _, c := range []int{1, 2, 3, 6} {
		allowed.Set(c)
	}
	p, err := load(root, &allowed)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 10}, p.nodes)
	assert.True(t, p.cpus[0].IsSet(1))
	assert.False(t, p.cpus[0].IsSet(0))
	assert.Equal(t, 2, p.cpus[1].Count())
	assert.Equal(t, 1, p.cpus[10].Count())
	assert.Nil(t, p.cpus[2])
	assert.Len(t, p.busy, 3)
	allowed.Zero()
	allowed.Set(2)
	_, err = load(root, &allowed)
	require.Error(t, err, "one node is nothing to spread over")
}

func TestParseList(t *testing.T) {
	t.Parallel()
	got, err := ParseList("0-2,5,7-8\n")
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 2, 5, 7, 8}, got)
	_, err = ParseList("1-x")
	require.Error(t, err)
}

// The tests below swap the package's active placement, so they do not run in parallel.

func TestNoHome(t *testing.T) {
	ctx := t.Context()
	assert.Equal(t, ctx, Home{}.With(ctx), "the zero Home names no node")
	_, ok := From(ctx)
	assert.False(t, ok)
	node, ok := From(home(3))
	assert.True(t, ok)
	assert.Equal(t, 3, node)
	usePlacement(t, nil)
	_, ok = From(HomeFor("a").With(ctx))
	assert.False(t, ok, "spreading is off")
	Pin(home(0))()
	onLockedThread(func() {
		undo := Prefer(home(0))
		mode, _ := mempolicy(t)
		assert.Equal(t, mpolDefault, mode)
		undo()
	})
}

func TestHomeForTakesNodesInTurnAndKeepsThem(t *testing.T) {
	usePlacement(t, &placement{nodes: []int{0, 1, 3}, cpus: map[int]*unix.CPUSet{}, homes: map[string]int{}})
	var got []int
	for _, id := range []string{"a", "b", "c", "d", "b", "e", "a"} {
		node, ok := From(HomeFor(id).With(t.Context()))
		require.True(t, ok)
		got = append(got, node)
	}
	assert.Equal(t, []int{0, 1, 3, 0, 1, 1, 0}, got)
}

func TestHomeForForgetsAllWhenFull(t *testing.T) {
	p := &placement{nodes: []int{0, 1}, cpus: map[int]*unix.CPUSet{}, homes: map[string]int{}}
	usePlacement(t, p)
	for i := range maxHomes {
		HomeFor(strconv.Itoa(i))
	}
	require.Len(t, p.homes, maxHomes)
	HomeFor("new")
	assert.Len(t, p.homes, 1)
}

func TestPinBindsThreadAndRestores(t *testing.T) {
	var orig unix.CPUSet
	require.NoError(t, unix.SchedGetaffinity(0, &orig))
	first := -1
	for c := range 1024 {
		if orig.IsSet(c) {
			first = c

			break
		}
	}
	require.GreaterOrEqual(t, first, 0)
	var one unix.CPUSet
	one.Set(first)
	p := &placement{nodes: []int{0, 1}, cpus: map[int]*unix.CPUSet{0: &one, 1: &orig}, busy: busyOf(0, 1)}
	usePlacement(t, p)
	// A copy for a sandbox at home on node 1 is in progress.
	p.busy[1].Add(1)
	onLockedThread(func() {
		before := affinity(t)
		unpin := Pin(home(0))
		assert.Equal(t, one, affinity(t))
		assert.Equal(t, int32(1), p.busy[0].Load())
		Pin(home(0))()
		assert.Equal(t, one, affinity(t), "an inner Pin keeps the outer binding")
		unpin()
		assert.Equal(t, before, affinity(t))
		assert.Equal(t, int32(0), p.busy[0].Load())
	})
}

func TestPinLeavesThreadAlone(t *testing.T) {
	p := twoNodes(t)
	onLockedThread(func() {
		before := affinity(t)
		// Only its own node busy: the copy is counted, the thread not bound.
		p.busy[0].Add(1)
		unpin := Pin(home(0))
		assert.Equal(t, before, affinity(t))
		assert.Equal(t, int32(2), p.busy[0].Load())
		unpin()
		assert.Equal(t, int32(1), p.busy[0].Load())
		// Another node busy, but a detached copy, no home, or one the placement does not know.
		p.busy[1].Add(1)
		unpin = Pin(Detached(home(0)))
		assert.Equal(t, before, affinity(t))
		assert.Equal(t, int32(2), p.busy[0].Load(), "a detached copy still counts")
		unpin()
		for _, ctx := range []context.Context{t.Context(), home(7)} {
			none := Pin(ctx)
			assert.Equal(t, before, affinity(t))
			none()
		}
	})
}

func TestSpreadingOnlyWhileOtherNodesBusy(t *testing.T) {
	p := &placement{nodes: []int{0, 1, 2}, cpus: map[int]*unix.CPUSet{}, busy: busyOf(0, 1, 2)}
	usePlacement(t, p)
	_, ok := Spreading(home(1))
	assert.False(t, ok, "nothing busy")
	p.busy[1].Add(1)
	_, ok = Spreading(home(1))
	assert.False(t, ok, "only its own node busy")
	p.busy[2].Add(1)
	node, ok := Spreading(home(1))
	assert.True(t, ok)
	assert.Equal(t, 1, node)
	_, ok = Spreading(Detached(home(1)))
	assert.False(t, ok, "detached")
	_, ok = Spreading(t.Context())
	assert.False(t, ok, "no home")
	_, ok = Spreading(home(5))
	assert.False(t, ok, "a node the placement does not know")
}

func TestPreferSetsHomeNodeAndRestores(t *testing.T) {
	// With nothing busy Pin would bind nothing, but Prefer applies.
	p := twoNodes(t)
	onLockedThread(func() {
		mode, _ := mempolicy(t)
		assert.Equal(t, mpolDefault, mode)
		before := affinity(t)
		undo := Prefer(home(0))
		mode, mask := mempolicy(t)
		assert.Equal(t, mpolPreferred, mode)
		assert.Equal(t, uint64(1), mask)
		assert.Equal(t, before, affinity(t), "Prefer does not move the thread")
		assert.Equal(t, int32(0), p.busy[0].Load(), "Prefer counts no copy")
		undo()
		mode, _ = mempolicy(t)
		assert.Equal(t, mpolDefault, mode)
		// A detached copy, no home, or one the placement does not know.
		for _, ctx := range []context.Context{Detached(home(0)), t.Context(), home(7)} {
			none := Prefer(ctx)
			m, _ := mempolicy(t)
			assert.Equal(t, mpolDefault, m)
			none()
		}
	})
}
