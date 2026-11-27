//go:build linux

package numaspread

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

const nodeDir = "/sys/devices/system/node"

// maxHomes bounds how many sandboxes the placement remembers the home of.
// When full it forgets them all: a sandbox resumed afterwards may get another
// node, which costs locality once and nothing else.
const maxHomes = 1 << 16

// placement holds the nodes a home may be on, in ascending order, and the
// CPUs of each that this process may run on.
type placement struct {
	nodes []int
	cpus  map[int]*unix.CPUSet
	// busy counts, per node, the copies in progress for sandboxes at home
	// there, bound or not. The map is filled by load and only read afterwards.
	busy map[int]*atomic.Int32

	mu    sync.Mutex
	next  int
	homes map[string]int // home node by sandbox ID
}

var (
	setupOnce sync.Once
	// active is nil while spreading is off. It is set once, before the first
	// home is handed out, and read only afterwards.
	active *placement
)

// get returns the placement, reading the switch and the topology on the first
// call. That call comes from HomeFor on a thread no Pin has narrowed: every
// Pin restores the mask before it lets go of the thread.
func get() *placement {
	setupOnce.Do(func() {
		if os.Getenv("E2B_NUMA_SPREAD_WORKERS") != "1" {
			return
		}
		var allowed unix.CPUSet
		if err := unix.SchedGetaffinity(0, &allowed); err != nil {
			fmt.Fprintf(os.Stderr, "numa spread workers: off, reading the CPU affinity: %v\n", err)

			return
		}
		p, err := load(nodeDir, &allowed)
		if err != nil {
			fmt.Fprintf(os.Stderr, "numa spread workers: off: %v\n", err)

			return
		}
		active = p
		fmt.Fprintf(os.Stderr, "numa spread workers: on, nodes %v\n", p.nodes)
	})

	return active
}

// load reads the CPUs of every node under root and keeps the nodes with at
// least one CPU in allowed. Spreading needs two such nodes.
func load(root string, allowed *unix.CPUSet) (*placement, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	p := &placement{cpus: make(map[int]*unix.CPUSet), busy: make(map[int]*atomic.Int32), homes: make(map[string]int)}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), "node")
		if !ok {
			continue
		}
		node, err := strconv.Atoi(rest)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, e.Name(), "cpulist"))
		if err != nil {
			return nil, err
		}
		list, err := parseList(string(data))
		if err != nil {
			return nil, fmt.Errorf("cpulist of node %d: %w", node, err)
		}

		var set unix.CPUSet
		for _, cpu := range list {
			if allowed.IsSet(cpu) {
				set.Set(cpu)
			}
		}
		if set.Count() == 0 {
			continue
		}
		p.nodes = append(p.nodes, node)
		p.cpus[node] = &set
		p.busy[node] = new(atomic.Int32)
	}
	slices.Sort(p.nodes)
	if len(p.nodes) < 2 {
		return nil, fmt.Errorf("%d node(s) with CPUs this process may use, nothing to spread over", len(p.nodes))
	}

	return p, nil
}

// parseList parses a kernel list such as "0-95,192-287".
func parseList(s string) ([]int, error) {
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		if part == "" {
			continue
		}
		lo, hi, isRange := strings.Cut(part, "-")
		first, err := strconv.Atoi(lo)
		if err != nil {
			return nil, err
		}
		last := first
		if isRange {
			if last, err = strconv.Atoi(hi); err != nil {
				return nil, err
			}
		}
		for n := first; n <= last; n++ {
			out = append(out, n)
		}
	}

	return out, nil
}

// HomeFor returns the home node of the sandbox with the given ID. A sandbox
// keeps the node it got first, so the resume of a paused sandbox moves its
// memory on the node that wrote the snapshot; new sandboxes take the nodes
// with CPUs this process may run on in turn. It names no node while spreading
// is off.
func HomeFor(sandboxID string) Home {
	p := get()
	if p == nil {
		return Home{}
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if node, ok := p.homes[sandboxID]; ok {
		return Home{node: node, set: true}
	}
	if len(p.homes) >= maxHomes {
		clear(p.homes)
	}
	node := p.nodes[p.next]
	p.next = (p.next + 1) % len(p.nodes)
	p.homes[sandboxID] = node

	return Home{node: node, set: true}
}

// othersBusy reports whether a copy for a sandbox at home on a node other than
// node is in progress.
func (p *placement) othersBusy(node int) bool {
	for n, c := range p.busy {
		if n != node && c.Load() > 0 {
			return true
		}
	}

	return false
}

// Spreading returns the home node carried by ctx while copies for sandboxes at
// home on other nodes are in progress and ctx is not Detached, the case in
// which Pin binds a copy to that node. Otherwise it returns false and a copy
// runs as without spreading.
func Spreading(ctx context.Context) (int, bool) {
	node, ok := From(ctx)
	if !ok {
		return 0, false
	}
	p := get()
	if p == nil || detached(ctx) || p.busy[node] == nil || !p.othersBusy(node) {
		return 0, false
	}

	return node, true
}

// Pin counts a copy in progress for the home node carried by ctx and, while
// copies for sandboxes at home on other nodes are in progress too, binds the
// calling goroutine to its thread and the thread to the CPUs of that node. It
// returns the function that undoes both. The same goroutine must call it as
// soon as the copy is done, before it waits for anything else, such as the
// next piece of work from a channel: while bound, the thread runs nothing but
// this goroutine.
//
// A copy with no other node busy is not bound: with one sandbox at a time
// there is no traffic to spread, and binding would only move the thread. Nor is
// a copy under Detached. Pin does nothing when ctx carries no home node, and
// binds nothing when the affinity cannot be changed.
func Pin(ctx context.Context) (unpin func()) {
	node, ok := From(ctx)
	if !ok {
		return noop
	}
	p := get()
	if p == nil {
		return noop
	}
	cpus, busy := p.cpus[node], p.busy[node]
	if cpus == nil || busy == nil {
		return noop
	}

	busy.Add(1)
	done := func() { busy.Add(-1) }
	if detached(ctx) || !p.othersBusy(node) {
		return done
	}

	runtime.LockOSThread()
	var prev unix.CPUSet
	if err := unix.SchedGetaffinity(0, &prev); err != nil {
		runtime.UnlockOSThread()

		return done
	}
	if prev == *cpus {
		// Already bound to this node, by an enclosing Pin.
		return func() {
			runtime.UnlockOSThread()
			done()
		}
	}
	if err := unix.SchedSetaffinity(0, cpus); err != nil {
		runtime.UnlockOSThread()

		return done
	}

	return func() {
		defer done()
		if err := unix.SchedSetaffinity(0, &prev); err != nil {
			// Stay locked: the narrowed thread then runs only this
			// goroutine, and the runtime ends the thread when the goroutine
			// exits.
			return
		}
		runtime.UnlockOSThread()
	}
}

// Memory policy modes of set_mempolicy(2).
const (
	mpolDefault   = 0
	mpolPreferred = 1
)

func setMempolicy(mode int, mask *uint64, maxnode uintptr) error {
	if _, _, errno := unix.Syscall(unix.SYS_SET_MEMPOLICY, uintptr(mode), uintptr(unsafe.Pointer(mask)), maxnode); errno != 0 {
		return errno
	}

	return nil
}

// Prefer makes the pages the calling thread allocates come from the home node
// carried by ctx, falling back to other nodes when it has none free, and
// returns the function that puts the default policy back. Unlike Pin it does
// not move the thread, so it costs two system calls and is applied whatever
// the other nodes do.
//
// It is meant for copies into guest memory: a page UFFDIO_COPY installs is
// allocated under the policy of the thread doing the copy. Spreading these
// pages over the nodes when a sandbox starts is what lets the copies of many
// sandboxes paused at once read through all memory controllers later, and
// sandboxes are often started one at a time, when Pin binds nothing.
//
// The same goroutine must call the returned function before it waits for
// anything else, as with Pin. Prefer does nothing when ctx carries no home
// node or is Detached, and changes nothing when the policy cannot be set.
func Prefer(ctx context.Context) (undo func()) {
	node, ok := From(ctx)
	if !ok || node < 0 || node >= 64 || detached(ctx) {
		return noop
	}
	p := get()
	if p == nil || p.cpus[node] == nil {
		return noop
	}

	runtime.LockOSThread()
	mask := uint64(1) << node
	// The kernel reads one bit fewer than maxnode, so 65 covers the 64 bits of
	// mask (libnuma passes its mask size plus one the same way).
	if err := setMempolicy(mpolPreferred, &mask, 65); err != nil {
		runtime.UnlockOSThread()

		return noop
	}

	return func() {
		if err := setMempolicy(mpolDefault, nil, 0); err != nil {
			// Stay locked, as in Pin: the thread then runs only this
			// goroutine and ends with it.
			return
		}
		runtime.UnlockOSThread()
	}
}
