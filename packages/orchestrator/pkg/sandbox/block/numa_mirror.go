package block

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/fallback"
	"github.com/e2b-dev/infra/packages/shared/pkg/logger"
	"github.com/e2b-dev/infra/packages/shared/pkg/numaspread"
)

// A resume installs the template's memory into the guest with UFFDIO_COPY, and
// every serving thread — the uffd loop and all of a sandbox's prefetch copy
// workers — reads from the one shared mapping of the template cache. Measured
// on a Kunpeng 950 host (2 sockets, 4 NUMA nodes), 64 concurrent 2 MiB copies
// out of a single shared source run at 14~50 GiB/s and swing widely between
// runs, while the same copies out of one source copy per node run at
// 72~101 GiB/s and are stable. The host itself is not the limit: 64 threads
// copying from private buffers reach 245 GiB/s.
//
// WrapNodeMirror keeps one copy of a read-only device's content per NUMA node
// and serves Slice from the copy on the node the caller runs on, so the shared
// read stops funnelling through one memory controller. It is opt-in
// (E2B_NUMA_TEMPLATE_MIRROR=1), costs one device-sized buffer per node, and
// every failure path falls back to the underlying device.
var (
	mirrorOnce    sync.Once
	mirrorEnabled bool

	// One template is mirrored at a time: a host creates most sandboxes from
	// the same base template, so one set of buffers serves them all while the
	// memory cost stays bounded. The mirror belongs to a build ID, not to a
	// device, so a template that was evicted and loaded again keeps using it;
	// a build's memory never changes.
	mirrorState   atomic.Pointer[deviceMirror]
	mirrorFilling atomic.Bool
	// mirrorRetryAt is when a fill may start again after one failed, in
	// mirrorNow time.
	mirrorRetryAt atomic.Int64

	// mirrorClockBase is the origin of mirrorNow.
	mirrorClockBase = time.Now()
)

// mirrorNow returns the nanoseconds since mirrorClockBase on the monotonic
// clock, so that a step of the wall clock does not move the idle and retry
// times.
func mirrorNow() int64 { return int64(time.Since(mirrorClockBase)) }

const (
	mirrorMaxBytes = int64(8) << 30
	mpolPreferred  = 1

	// mirrorChunk bounds each read into a mirror buffer. Reading the whole
	// device at once ends in a single memmove of gigabytes, which the Go
	// runtime cannot preempt, so a GC stop-the-world that starts meanwhile
	// stalls every goroutine of the process until the copy is done. On a
	// freshly started orchestrator the first burst of creates both triggers
	// the mirror and grows the heap through several GCs.
	mirrorChunk = int64(4) << 20

	// mirrorIdle is how long a mirror must have served no read before a
	// create from another template may replace it.
	mirrorIdle = 10 * time.Minute
	// mirrorReleaseDelay is how long a replaced mirror stays readable. Slice
	// hands out views of the mirror without learning when the caller is done
	// with them; a page copy takes far less than this, and a mirror is only
	// replaced after mirrorIdle without reads.
	mirrorReleaseDelay = time.Minute
	// mirrorUnmapDelay is how long the address range of a released mirror
	// stays reserved, after its memory is given back, before it is unmapped.
	mirrorUnmapDelay = time.Hour
	// mirrorRetireChunk is how much of a retired mirror is freed per call.
	mirrorRetireChunk = 64 << 20
	mirrorRetry       = time.Minute
)

type deviceMirror struct {
	buildID string
	size    int64
	// bufs holds the copy of each node by node number, nil for a node
	// without one.
	bufs [][]byte
	// lastUse is when the mirror last served a read, in mirrorNow time,
	// kept to within a second.
	lastUse atomic.Int64
}

func (mir *deviceMirror) touch(now int64) {
	if now-mir.lastUse.Load() > int64(time.Second) {
		mir.lastUse.Store(now)
	}
}

func (mir *deviceMirror) unmap() {
	for _, b := range mir.bufs {
		if b != nil {
			_ = unix.Munmap(b)
		}
	}
}

// retire gives the memory of a replaced mirror back and keeps its address
// range reserved but inaccessible for mirrorUnmapDelay, so the kernel cannot
// map anything else, such as another sandbox's memory, where a view handed
// out before the swap still points. Until the range is unmapped a page fill
// from such a view fails before it copies, as from a bad source.
func (mir *deviceMirror) retire() {
	// Listed first: page fills check the list before anything else, so the
	// steps below may leave the pages resident but unreadable for a while.
	retiredMirrors.add(mir.bufs)
	for _, b := range mir.bufs {
		if b == nil {
			continue
		}
		// Freeing gigabytes in one call holds the mmap lock of the process
		// for long, and a writer queued on it stalls every fault behind it.
		// Chunks let the queue move in between. The mapping over the then
		// empty range only returns the commit charge.
		var err error
		for off := 0; off < len(b) && err == nil; off += mirrorRetireChunk {
			chunk := b[off:min(off+mirrorRetireChunk, len(b))]
			if err = unix.Mprotect(chunk, unix.PROT_NONE); err == nil {
				err = unix.Madvise(chunk, unix.MADV_DONTNEED)
			}
		}
		if err == nil {
			_, err = unix.MmapPtr(-1, 0, unsafe.Pointer(&b[0]), uintptr(len(b)), unix.PROT_NONE,
				unix.MAP_PRIVATE|unix.MAP_ANONYMOUS|unix.MAP_FIXED|unix.MAP_NORESERVE)
		}
		if err != nil {
			logger.L().Warn(context.Background(), "numa template mirror: retiring a copy", zap.String("build_id", mir.buildID), zap.Error(err))
		}
	}
	time.AfterFunc(mirrorUnmapDelay, func() {
		mir.unmap()
		retiredMirrors.remove(mir.bufs)
	})
}

// retiredMirrors holds the buffers of the retired mirrors that are still
// mapped. Every page fill looks them up, so the list is replaced, not changed,
// and read without a lock.
var retiredMirrors retiredBufs

type retiredBufs struct {
	mu   sync.Mutex
	bufs atomic.Pointer[[][]byte]
}

func (r *retiredBufs) add(bufs [][]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var next [][]byte
	if cur := r.bufs.Load(); cur != nil {
		next = slices.Clone(*cur)
	}
	for _, b := range bufs {
		if b != nil {
			next = append(next, b)
		}
	}
	r.bufs.Store(&next)
}

func (r *retiredBufs) remove(bufs [][]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.bufs.Load()
	if cur == nil {
		return
	}
	next := slices.DeleteFunc(slices.Clone(*cur), func(b []byte) bool {
		return slices.ContainsFunc(bufs, func(x []byte) bool { return len(x) > 0 && &x[0] == &b[0] })
	})
	r.bufs.Store(&next)
}

// holds reports whether p overlaps a retired buffer.
func (r *retiredBufs) holds(p []byte) bool {
	cur := r.bufs.Load()
	if cur == nil || len(*cur) == 0 || len(p) == 0 {
		return false
	}
	start := uintptr(unsafe.Pointer(&p[0]))
	end := start + uintptr(len(p))
	for _, b := range *cur {
		base := uintptr(unsafe.Pointer(&b[0]))
		if start < base+uintptr(len(b)) && end > base {
			return true
		}
	}

	return false
}

// copies counts the nodes that hold a copy.
func (mir *deviceMirror) copies() int {
	n := 0
	for _, b := range mir.bufs {
		if b != nil {
			n++
		}
	}

	return n
}

// WithMirrorView returns d for SkipUnchangedBlocks, which then compares the
// dirty blocks against the per-node mirror of buildID, the build d holds,
// instead of copying the blocks out of d, while that mirror is ready. d is
// returned unchanged when the mirror is off.
func WithMirrorView(d ReadonlyDevice, buildID string) ReadonlyDevice {
	if !numaMirrorEnabled() || d == nil || buildID == "" {
		return d
	}

	return &mirrorView{ReadonlyDevice: d, buildID: buildID}
}

type mirrorView struct {
	ReadonlyDevice

	buildID string
}

// mirrorViewer is a base that can show its content from the mirror.
type mirrorViewer interface {
	mirrorSlice(off, length int64) ([]byte, bool)
}

// mirrorSlice returns [off, off+length) of the device from the mirror of its
// build, if that mirror is ready. The mirror is anonymous memory filled before
// it was published and stays readable for mirrorReleaseDelay after it is
// replaced, so a comparison that reads the slice at once neither raises
// SIGBUS for a disk error nor meets the retirement, unlike a slice of the
// device's own cache.
func (v *mirrorView) mirrorSlice(off, length int64) ([]byte, bool) {
	mir := mirrorState.Load()
	if mir == nil || mir.buildID != v.buildID || off < 0 || length <= 0 || off+length > mir.size {
		return nil, false
	}
	// Any copy will do when this node has none.
	buf := []byte(nil)
	if node := currentNode(); node >= 0 && node < len(mir.bufs) {
		buf = mir.bufs[node]
	}
	for i := 0; buf == nil && i < len(mir.bufs); i++ {
		buf = mir.bufs[i]
	}
	if buf == nil {
		return nil, false
	}
	mir.touch(mirrorNow())

	return buf[off : off+length], true
}

// mirrorHolds reports whether p lies in a buffer of the current mirror.
func mirrorHolds(p []byte) bool {
	mir := mirrorState.Load()
	if mir == nil {
		return false
	}
	for _, b := range mir.bufs {
		if within(p, b) {
			return true
		}
	}

	return false
}

func numaMirrorEnabled() bool {
	mirrorOnce.Do(func() {
		mirrorEnabled = os.Getenv("E2B_NUMA_TEMPLATE_MIRROR") == "1"
	})

	return mirrorEnabled
}

// WrapNodeMirror returns d unchanged unless the per-node mirror is enabled, in
// which case reads of d, the memory of build buildID, go through node-local
// copies of its content. Wrap the memory of the templates sandboxes are created
// from, not of snapshots, which are resumed once each.
func WrapNodeMirror(d ReadonlyDevice, buildID string) ReadonlyDevice {
	if !numaMirrorEnabled() || d == nil || buildID == "" {
		return d
	}

	return &mirroredDevice{ReadonlyDevice: d, buildID: buildID}
}

type mirroredDevice struct {
	ReadonlyDevice

	buildID string
}

func (m *mirroredDevice) Slice(ctx context.Context, off, length int64) ([]byte, error) {
	mir := mirrorState.Load()
	if mir != nil && mir.buildID == m.buildID {
		end := off + length
		if off >= 0 && length > 0 && end <= mir.size {
			// The copy on the sandbox's home node while the prefetch copy
			// workers are bound to it, else the one on the caller's node.
			node, ok := numaspread.Spreading(ctx)
			if !ok || node >= len(mir.bufs) || mir.bufs[node] == nil {
				node = currentNode()
			}
			if node >= 0 && node < len(mir.bufs) && mir.bufs[node] != nil {
				mir.touch(mirrorNow())

				return mir.bufs[node][off:end], nil
			}
		}
	} else {
		m.startMirror(mir)
	}

	return m.ReadonlyDevice.Slice(ctx, off, length)
}

// startMirror fills the per-node copies of this device in the background, so
// the create that triggers it is not delayed. It replaces cur, the mirror of
// another build, only once cur has been idle for mirrorIdle.
func (m *mirroredDevice) startMirror(cur *deviceMirror) {
	now := mirrorNow()
	if cur != nil && now-cur.lastUse.Load() < int64(mirrorIdle) {
		return
	}
	if now < mirrorRetryAt.Load() || !mirrorFilling.CompareAndSwap(false, true) {
		return
	}

	src, buildID := m.ReadonlyDevice, m.buildID
	go func() {
		defer mirrorFilling.Store(false)

		mir, err := buildMirror(src, buildID)
		if err != nil {
			logger.L().Warn(context.Background(), "numa template mirror not built, pages are filled from the template cache",
				zap.String("build_id", buildID), zap.Duration("retry_in", mirrorRetry), zap.Error(err))
			fallback.Note(nil, "block.numa_mirror", "build") //nolint:staticcheck // no ctx here
			mirrorRetryAt.Store(mirrorNow() + int64(mirrorRetry))

			return
		}
		mir.lastUse.Store(mirrorNow())
		if old := mirrorState.Swap(mir); old != nil {
			time.AfterFunc(mirrorReleaseDelay, old.retire)
		}
		go watchMirrorMemory(mir)
		logger.L().Info(context.Background(), "numa template mirror ready",
			zap.String("build_id", buildID), zap.Int("nodes", mir.copies()), zap.Int64("bytes_per_node", mir.size))
	}()
}

func buildMirror(src ReadonlyDevice, buildID string) (*deviceMirror, error) {
	size, err := src.Size(context.Background())
	if err != nil {
		return nil, err
	}
	if size <= 0 || size > mirrorMaxBytes {
		return nil, fmt.Errorf("size %d is out of range", size)
	}
	nodes := mirrorNodes()
	if err := checkMemoryFor(int64(len(nodes)) * size); err != nil {
		return nil, err
	}

	mir := &deviceMirror{buildID: buildID, size: size, bufs: make([][]byte, nodes[len(nodes)-1]+1)}
	for _, node := range nodes {
		buf, err := allocOnNode(size, node)
		if err != nil {
			// A node the kernel will not place memory on gets no copy, and
			// the other nodes keep theirs.
			logger.L().Warn(context.Background(), "numa template mirror: no copy on a node",
				zap.String("build_id", buildID), zap.Int("node", node), zap.Error(err))

			continue
		}
		if err := fillMirror(src, buf); err != nil {
			_ = unix.Munmap(buf)
			mir.unmap()

			return nil, fmt.Errorf("node %d: %w", node, err)
		}
		mir.bufs[node] = buf
	}
	if mir.copies() == 0 {
		return nil, errors.New("no node took a copy")
	}

	return mir, nil
}

// checkMemoryFor refuses a mirror of total bytes unless MemAvailable is at
// least twice as much, so the mirror never takes more than half of it.
func checkMemoryFor(total int64) error {
	avail, err := memAvailable()
	if err != nil {
		return err
	}
	if avail < 2*total {
		return fmt.Errorf("needs %d bytes, only %d available", total, avail)
	}

	return nil
}

// The template mirror is anonymous memory, up to mirrorMaxBytes per NUMA node,
// that the kernel cannot reclaim; it was checked against MemAvailable only
// when it was built. watchMirrorMemory gives it back once the node needs the
// memory more: when MemAvailable falls below the mirror's own size, the
// mirror is released as a replaced one is (readable for mirrorReleaseDelay,
// then retired), reads go to the template cache again, and no mirror is
// built for mirrorPressureBackoff.
var (
	mirrorPressureEvery   = 10 * time.Second
	mirrorPressureBackoff = 10 * time.Minute

	// memAvailable and retireMirrorLater are replaced by tests.
	memAvailable      = readMemAvailable
	retireMirrorLater = func(mir *deviceMirror) { time.AfterFunc(mirrorReleaseDelay, mir.retire) }
)

// watchMirrorMemory checks the memory of the node every mirrorPressureEvery
// while mir is the mirror.
func watchMirrorMemory(mir *deviceMirror) {
	t := time.NewTicker(mirrorPressureEvery)
	defer t.Stop()
	for range t.C {
		if mirrorState.Load() != mir || releaseMirrorUnderPressure(mir) {
			return
		}
	}
}

// releaseMirrorUnderPressure releases mir when MemAvailable is below its
// size and reports whether it did.
func releaseMirrorUnderPressure(mir *deviceMirror) bool {
	avail, err := memAvailable()
	total := int64(mir.copies()) * mir.size
	if err != nil || avail >= total {
		return false
	}
	if !mirrorState.CompareAndSwap(mir, nil) {
		return false
	}
	mirrorRetryAt.Store(mirrorNow() + int64(mirrorPressureBackoff))
	retireMirrorLater(mir)
	logger.L().Warn(context.Background(), "numa template mirror released: the node is short of memory",
		zap.String("build_id", mir.buildID),
		zap.Int64("mirror_bytes", total),
		zap.Int64("mem_available_bytes", avail),
		zap.Duration("no_mirror_for", mirrorPressureBackoff))

	return true
}

// readMemAvailable returns MemAvailable of /proc/meminfo in bytes.
func readMemAvailable() (int64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}

	return memAvailableIn(string(data))
}

func memAvailableIn(meminfo string) (int64, error) {
	for _, line := range strings.Split(meminfo, "\n") {
		rest, ok := strings.CutPrefix(line, "MemAvailable:")
		if !ok {
			continue
		}
		kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
		if err != nil {
			return 0, err
		}

		return kb << 10, nil
	}

	return 0, errors.New("no MemAvailable in /proc/meminfo")
}

// fillMirror copies src into buf mirrorChunk bytes at a time.
func fillMirror(src ReadonlyDevice, buf []byte) error {
	for off := int64(0); off < int64(len(buf)); off += mirrorChunk {
		end := min(off+mirrorChunk, int64(len(buf)))
		n, err := src.ReadAt(context.Background(), buf[off:end], off)
		if err == nil && int64(n) != end-off {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
	}

	return nil
}

// allocOnNode maps size bytes preferring one NUMA node, asking for hugepages
// so the copy source is walked through as few page table levels as possible.
// Preferred, not bound: when the node runs short the kernel takes pages from
// another node, and the copy is only slower, instead of invoking the OOM
// killer, whose likeliest victim is the orchestrator.
func allocOnNode(size int64, node int) ([]byte, error) {
	buf, err := unix.Mmap(-1, 0, int(size), unix.PROT_READ|unix.PROT_WRITE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		return nil, err
	}

	// mbind before the first touch so every page lands on the target node.
	mask := make([]uint64, (node/64)+1)
	mask[node/64] = 1 << (uint(node) % 64)
	_, _, errno := unix.Syscall6(unix.SYS_MBIND,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(size), mpolPreferred,
		uintptr(unsafe.Pointer(&mask[0])), uintptr(len(mask)*64+1), 0)
	if errno != 0 {
		_ = unix.Munmap(buf)

		return nil, errno
	}
	_ = unix.Madvise(buf, unix.MADV_HUGEPAGE)

	return buf, nil
}

// mirrorNodes returns the nodes to hold a copy: those with CPUs, as only
// they are ever the current node, and with memory this process may use.
// Without the sysfs and procfs lists it falls back to every node.
func mirrorNodes() []int {
	cpus, err1 := readNodeList("/sys/devices/system/node/has_cpu")
	mems, err2 := readNodeList("/sys/devices/system/node/has_memory")
	allowed, err3 := memsAllowed()
	if err1 != nil || err2 != nil || err3 != nil {
		return onlineNodes()
	}

	var nodes []int
	for _, n := range cpus {
		if slices.Contains(mems, n) && slices.Contains(allowed, n) {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 {
		return onlineNodes()
	}

	return nodes
}

func readNodeList(path string) ([]int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	return parseNodeList(string(data))
}

func memsAllowed() ([]int, error) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "Mems_allowed_list:"); ok {
			return parseNodeList(rest)
		}
	}

	return nil, errors.New("no Mems_allowed_list in /proc/self/status")
}

// parseNodeList parses a kernel list such as "0-3,5", in ascending order.
func parseNodeList(s string) ([]int, error) {
	var nodes []int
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
			nodes = append(nodes, n)
		}
	}
	slices.Sort(nodes)

	return nodes, nil
}

func onlineNodes() []int {
	var nodes []int
	for i := 0; ; i++ {
		if _, err := os.Stat(fmt.Sprintf("/sys/devices/system/node/node%d", i)); err != nil {
			break
		}
		nodes = append(nodes, i)
	}
	if len(nodes) == 0 {
		return []int{0}
	}

	return nodes
}

func currentNode() int {
	var cpu, node uint32
	_, _, errno := unix.Syscall(unix.SYS_GETCPU,
		uintptr(unsafe.Pointer(&cpu)), uintptr(unsafe.Pointer(&node)), 0)
	if errno != 0 {
		return -1
	}

	return int(node)
}
