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

// maxHomes bounds the remembered homes; when full all are forgotten, which costs a resumed sandbox locality once.
const maxHomes = 1 << 16

// placement holds the nodes a home may be on, ascending, and the CPUs of each this process may run on.
type placement struct {
	nodes []int
	cpus  map[int]*unix.CPUSet
	// busy counts per node the copies in progress for sandboxes at home there; filled by load, read-only after.
	busy  map[int]*atomic.Int32
	mu    sync.Mutex
	next  int
	homes map[string]int // home node by sandbox ID
}

var (
	setupOnce sync.Once
	// active is nil while spreading is off; set once before the first home is handed out, read-only after.
	active *placement
)

// get reads the switch and the topology on the first call, from HomeFor on a thread no Pin has narrowed (every
// Pin restores the mask before it lets go of the thread), so the affinity it reads is the process's.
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

// HomeFor returns the home node of a sandbox: the one it got first, so a resume copies its memory on the node that
// wrote the snapshot; new sandboxes take the nodes in turn.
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

func (p *placement) othersBusy(node int) bool {
	for n, c := range p.busy {
		if n != node && c.Load() > 0 {
			return true
		}
	}

	return false
}

// Spreading returns the home node carried by ctx when Pin would bind a copy to it.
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

// Pin counts a copy for the home node of ctx and, while other nodes have copies in progress, binds the thread to
// that node's CPUs; the same goroutine must call unpin right after the copy, as the bound thread runs only it.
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
			// Stay locked so the runtime ends the narrowed thread with the goroutine.
			return
		}
		runtime.UnlockOSThread()
	}
}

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

// Prefer makes the thread allocate from the home node of ctx until undo, called as with Pin: a page UFFDIO_COPY
// installs follows the copier's policy, so this spreads guest memory even for sandboxes started one at a time.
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
	// The kernel reads maxnode-1 bits, so 65 covers the 64 bits of mask (as libnuma does).
	if err := setMempolicy(mpolPreferred, &mask, 65); err != nil {
		runtime.UnlockOSThread()

		return noop
	}

	return func() {
		if err := setMempolicy(mpolDefault, nil, 0); err != nil {
			// Stay locked, as in Pin: the thread ends with the goroutine.
			return
		}
		runtime.UnlockOSThread()
	}
}
