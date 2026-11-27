//go:build linux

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

// usePlacement makes p the active placement for the test, as if the switch
// were on, and puts the previous one back afterwards.
func usePlacement(t *testing.T, p *placement) {
	t.Helper()
	setupOnce.Do(func() {})
	prev := active
	active = p
	t.Cleanup(func() { active = prev })
}

// busyOf returns a busy count for each of nodes, as load sets up.
func busyOf(nodes ...int) map[int]*atomic.Int32 {
	m := make(map[int]*atomic.Int32)
	for _, n := range nodes {
		m[n] = new(atomic.Int32)
	}

	return m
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
	assert.Nil(t, p.busy[2])
}

func TestLoadNeedsTwoNodes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeNode(t, root, "0", "0-3")
	writeNode(t, root, "1", "4-7")

	var allowed unix.CPUSet
	allowed.Set(2)
	_, err := load(root, &allowed)
	require.Error(t, err)
}

func TestParseList(t *testing.T) {
	t.Parallel()
	got, err := parseList("0-2,5,7-8\n")
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 2, 5, 7, 8}, got)

	_, err = parseList("1-x")
	require.Error(t, err)
}

func TestHomeZeroValueNamesNoNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	assert.Equal(t, ctx, Home{}.With(ctx))
	_, ok := From(ctx)
	assert.False(t, ok)

	node, ok := From(Home{node: 3, set: true}.With(ctx))
	assert.True(t, ok)
	assert.Equal(t, 3, node)
}

// The tests below swap the package's active placement, so they do not run in
// parallel.

func TestHomeForTakesNodesInTurnAndKeepsThem(t *testing.T) {
	usePlacement(t, &placement{nodes: []int{0, 1, 3}, cpus: map[int]*unix.CPUSet{}, homes: map[string]int{}})

	home := func(id string) int {
		node, ok := HomeFor(id).Node()
		require.True(t, ok)

		return node
	}
	var got []int
	for _, id := range []string{"a", "b", "c", "d", "b", "e", "a"} {
		got = append(got, home(id))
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

func TestHomeForOffNamesNoNode(t *testing.T) {
	usePlacement(t, nil)

	_, ok := HomeFor("a").Node()
	assert.False(t, ok)
	// With no placement a home carried by ctx is ignored as well.
	unpin := Pin(Home{node: 0, set: true}.With(context.Background()))
	unpin()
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

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Keep the goroutine on one thread across the unpin, so the mask read
		// afterwards is the one Pin changed.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		var before unix.CPUSet
		assert.NoError(t, unix.SchedGetaffinity(0, &before))

		unpin := Pin(Home{node: 0, set: true}.With(context.Background()))
		var during unix.CPUSet
		assert.NoError(t, unix.SchedGetaffinity(0, &during))
		assert.Equal(t, one, during)
		assert.Equal(t, int32(1), p.busy[0].Load())

		// A nested Pin to the same node keeps the binding, and its undo
		// leaves the outer one in place.
		inner := Pin(Home{node: 0, set: true}.With(context.Background()))
		inner()
		var afterInner unix.CPUSet
		assert.NoError(t, unix.SchedGetaffinity(0, &afterInner))
		assert.Equal(t, one, afterInner)

		unpin()
		var after unix.CPUSet
		assert.NoError(t, unix.SchedGetaffinity(0, &after))
		assert.Equal(t, before, after)
		assert.Equal(t, int32(0), p.busy[0].Load())
	}()
	<-done
}

func TestPinAloneCountsButLeavesThreadAlone(t *testing.T) {
	var one unix.CPUSet
	one.Set(0)
	p := &placement{nodes: []int{0, 1}, cpus: map[int]*unix.CPUSet{0: &one, 1: &one}, busy: busyOf(0, 1)}
	usePlacement(t, p)
	// Another copy for the same node does not count as another node busy.
	p.busy[0].Add(1)

	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		var before, during unix.CPUSet
		assert.NoError(t, unix.SchedGetaffinity(0, &before))
		unpin := Pin(Home{node: 0, set: true}.With(context.Background()))
		assert.NoError(t, unix.SchedGetaffinity(0, &during))
		assert.Equal(t, before, during)
		assert.Equal(t, int32(2), p.busy[0].Load())
		unpin()
		assert.Equal(t, int32(1), p.busy[0].Load())
	}()
	<-done
}

func TestSpreadingOnlyWhileOtherNodesBusy(t *testing.T) {
	p := &placement{nodes: []int{0, 1, 2}, cpus: map[int]*unix.CPUSet{}, busy: busyOf(0, 1, 2)}
	usePlacement(t, p)
	ctx := Home{node: 1, set: true}.With(context.Background())

	_, ok := Spreading(ctx)
	assert.False(t, ok, "nothing busy")
	p.busy[1].Add(1)
	_, ok = Spreading(ctx)
	assert.False(t, ok, "only its own node busy")
	p.busy[2].Add(1)
	node, ok := Spreading(ctx)
	assert.True(t, ok)
	assert.Equal(t, 1, node)

	_, ok = Spreading(context.Background())
	assert.False(t, ok, "no home")
	_, ok = Spreading(Home{node: 5, set: true}.With(context.Background()))
	assert.False(t, ok, "a node the placement does not know")
}

func TestDetachedCountsButNeverBindsOrPrefers(t *testing.T) {
	var one unix.CPUSet
	one.Set(0)
	// Node 0 exists on every Linux host. Node 1 is busy, so Pin and Spreading
	// would bind to node 0 if ctx were not Detached.
	p := &placement{nodes: []int{0, 1}, cpus: map[int]*unix.CPUSet{0: &one, 1: &one}, busy: busyOf(0, 1)}
	usePlacement(t, p)
	p.busy[1].Add(1)
	ctx := Detached(Home{node: 0, set: true}.With(context.Background()))

	_, ok := Spreading(ctx)
	assert.False(t, ok)

	onLockedThread(func() {
		var before, during unix.CPUSet
		assert.NoError(t, unix.SchedGetaffinity(0, &before))
		unpin := Pin(ctx)
		assert.NoError(t, unix.SchedGetaffinity(0, &during))
		assert.Equal(t, before, during)
		assert.Equal(t, int32(1), p.busy[0].Load(), "a detached copy still counts")
		unpin()
		assert.Equal(t, int32(0), p.busy[0].Load())

		undo := Prefer(ctx)
		mode, _ := mempolicy(t)
		assert.Equal(t, mpolDefault, mode)
		undo()
	})
}

func TestPinWithoutHomeLeavesThreadAlone(t *testing.T) {
	var one unix.CPUSet
	one.Set(0)
	p := &placement{nodes: []int{0, 1}, cpus: map[int]*unix.CPUSet{0: &one, 1: &one}, busy: busyOf(0, 1)}
	usePlacement(t, p)
	p.busy[1].Add(1)

	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		var before, during unix.CPUSet
		assert.NoError(t, unix.SchedGetaffinity(0, &before))
		unpin := Pin(context.Background())
		assert.NoError(t, unix.SchedGetaffinity(0, &during))
		unpin()
		assert.Equal(t, before, during)

		// A node the placement does not know is ignored too.
		unpin = Pin(Home{node: 7, set: true}.With(context.Background()))
		assert.NoError(t, unix.SchedGetaffinity(0, &during))
		unpin()
		assert.Equal(t, before, during)
	}()
	<-done
}

// mempolicy returns the memory policy mode and node mask of the calling thread.
func mempolicy(t *testing.T) (int, uint64) {
	t.Helper()
	var mode int32
	var mask uint64
	_, _, errno := unix.Syscall6(unix.SYS_GET_MEMPOLICY, uintptr(unsafe.Pointer(&mode)), uintptr(unsafe.Pointer(&mask)), 65, 0, 0, 0)
	assert.Zero(t, errno)

	return int(mode), mask
}

// onLockedThread runs f on a goroutine locked to its thread, so the memory
// policy read in f is that of the thread Prefer changed.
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

func TestPreferSetsHomeNodeAndRestores(t *testing.T) {
	var one unix.CPUSet
	one.Set(0)
	// Node 0 exists on every Linux host. Nothing else is busy, so Pin would
	// leave the thread alone, while Prefer applies anyway.
	p := &placement{nodes: []int{0, 1}, cpus: map[int]*unix.CPUSet{0: &one, 1: &one}, busy: busyOf(0, 1)}
	usePlacement(t, p)

	onLockedThread(func() {
		mode, _ := mempolicy(t)
		assert.Equal(t, mpolDefault, mode)

		var before, during unix.CPUSet
		assert.NoError(t, unix.SchedGetaffinity(0, &before))
		undo := Prefer(Home{node: 0, set: true}.With(context.Background()))
		mode, mask := mempolicy(t)
		assert.Equal(t, mpolPreferred, mode)
		assert.Equal(t, uint64(1), mask)
		assert.NoError(t, unix.SchedGetaffinity(0, &during))
		assert.Equal(t, before, during, "Prefer does not move the thread")
		assert.Equal(t, int32(0), p.busy[0].Load(), "Prefer counts no copy")

		undo()
		mode, _ = mempolicy(t)
		assert.Equal(t, mpolDefault, mode)
	})
}

func TestPreferWithoutHomeDoesNothing(t *testing.T) {
	var one unix.CPUSet
	one.Set(0)
	usePlacement(t, &placement{nodes: []int{0, 1}, cpus: map[int]*unix.CPUSet{0: &one, 1: &one}, busy: busyOf(0, 1)})

	onLockedThread(func() {
		undo := Prefer(context.Background())
		mode, _ := mempolicy(t)
		assert.Equal(t, mpolDefault, mode, "no home")
		undo()

		undo = Prefer(Home{node: 7, set: true}.With(context.Background()))
		mode, _ = mempolicy(t)
		assert.Equal(t, mpolDefault, mode, "a node the placement does not know")
		undo()
	})
}

func TestPreferOffDoesNothing(t *testing.T) {
	usePlacement(t, nil)

	onLockedThread(func() {
		undo := Prefer(Home{node: 0, set: true}.With(context.Background()))
		mode, _ := mempolicy(t)
		assert.Equal(t, mpolDefault, mode)
		undo()
	})
}
