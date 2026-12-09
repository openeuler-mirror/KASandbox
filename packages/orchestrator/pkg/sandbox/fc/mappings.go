package fc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// GuestRegionUffdMapping is one region of Firecracker's guest memory: where
// the region sits in the flat memory-file offset space — the space the dirty
// bitmaps and the revert memory file are indexed in — and the host virtual
// address the region is mapped at in the Firecracker process.
type GuestRegionUffdMapping struct {
	BaseHostVirtAddr uint64 `json:"base_host_virt_addr"`
	Size             uint64 `json:"size"`
	Offset           uint64 `json:"offset"`
	PageSize         uint64 `json:"page_size"`
}

type memoryMappingsResponse struct {
	Mappings []GuestRegionUffdMapping `json:"mappings"`
}

// MemoryMappings returns the live guest-memory layout of the Firecracker
// process. The endpoint is not in the generated OpenAPI client (it exists
// only in the fork), so this is a plain HTTP call over the API socket, built
// the same way as the rollback call.
func (p *Process) MemoryMappings(ctx context.Context) ([]GuestRegionUffdMapping, error) {
	return p.client.memoryMappings(ctx, p.firecrackerSocketPath)
}

func (c *apiClient) memoryMappings(ctx context.Context, socketPath string) ([]GuestRegionUffdMapping, error) {
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer

				return d.DialContext(ctx, "unix", socketPath)
			},
			// Same reason as rollbackSnapshot: this client lives for one call,
			// so a pooled connection would stay open against the API server's
			// connection cap.
			DisableKeepAlives: true,
		},
		// The reply is a handful of mappings even for the largest guests.
		Timeout: 10 * time.Second,
	}
	defer httpClient.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/memory/mappings", nil)
	if err != nil {
		return nil, fmt.Errorf("error building memory mappings request: %w", err)
	}

	res, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("error calling memory mappings: %w", err)
	}
	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("error reading memory mappings response: %w", err)
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("memory mappings request failed with %d: %s", res.StatusCode, string(body))
	}

	var out memoryMappingsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("error parsing memory mappings response: %w", err)
	}

	if len(out.Mappings) == 0 {
		return nil, fmt.Errorf("firecracker reports no guest memory mappings")
	}

	return out.Mappings, nil
}

// GuestMemWriter writes into the guest memory of the Firecracker process it
// was built from, translating flat memory-file offsets through the
// /memory/mappings layout and pushing bytes with process_vm_writev. It is
// for rolling a paused VM back in place without staging a memory file: the
// regions are stable while the VM stays paused, which is the only time this
// writer is used.
type GuestMemWriter struct {
	pid      int
	mappings []GuestRegionUffdMapping
	// touched reports whether any write has been attempted against guest
	// memory. It is set on entry to the first write, before the syscall:
	// a write that then fails mid-flight may still have landed bytes, so
	// the flag errs on the side of "memory changed". MaterializeRevertDirect
	// reads it to tell a resumable failure from a torn one.
	touched atomic.Bool
}

// Touched reports whether any write into guest memory has been attempted
// since the writer was created.
func (w *GuestMemWriter) Touched() bool {
	return w.touched.Load()
}

// NewGuestMemWriter snapshots the Firecracker process's guest-memory layout.
// The layout is fetched once per process and cached there: Firecracker maps
// guest memory at boot and never remaps it while the process lives, so the
// first answer stays the answer — and a rollback's freeze window is the
// worst possible place to spend a round trip re-asking. A failed fetch is
// not cached.
func (p *Process) NewGuestMemWriter(ctx context.Context) (*GuestMemWriter, error) {
	p.memMappingsMu.Lock()
	mappings := p.memMappings
	p.memMappingsMu.Unlock()

	if mappings == nil {
		var err error

		mappings, err = p.MemoryMappings(ctx)
		if err != nil {
			return nil, err
		}

		p.memMappingsMu.Lock()
		p.memMappings = mappings
		p.memMappingsMu.Unlock()
	}

	pid, err := p.Pid()
	if err != nil {
		return nil, err
	}

	return &GuestMemWriter{pid: pid, mappings: mappings}, nil
}

// WriteAt writes len(b) bytes of guest memory at the flat memory-file offset
// off. This is a plain host-side write: KVM's dirty log never sees it, and a
// page that is not present faults in under the write (UFFD serves it like
// any other access) and is overwritten immediately after.
//
// Any error must be treated as if guest memory was already touched: a short
// or failed write leaves the target range partly written.
func (w *GuestMemWriter) WriteAt(b []byte, off int64) error {
	w.touched.Store(true)

	written := 0
	for written < len(b) {
		host, n, err := w.hostRange(uint64(off)+uint64(written), uint64(len(b)-written))
		if err != nil {
			return err
		}

		chunk := b[written : written+int(n)]
		local := []unix.Iovec{{Base: &chunk[0], Len: uint64(len(chunk))}}
		remote := []unix.RemoteIovec{{Base: uintptr(host), Len: len(chunk)}}

		nw, err := unix.ProcessVMWritev(w.pid, local, remote, 0)
		if err != nil {
			return fmt.Errorf("failed to write guest memory at offset %d: %w", off+int64(written), err)
		}
		if nw == 0 {
			return fmt.Errorf("short write of guest memory at offset %d", off+int64(written))
		}

		written += nw
	}

	return nil
}

// iovMaxBatch keeps one WriteVec call comfortably under IOV_MAX; batches
// larger than this are split across calls.
const iovMaxBatch = 512

// WriteVec writes scattered pieces — pieces[i] to flat offsets[i] — in as
// few syscalls as possible: one process_vm_writev moves up to iovMaxBatch
// pieces, each pair of matched local and remote iovecs pointing wherever
// in the Firecracker process that piece's offset translates to. This is
// what makes a revert set of thousands of scattered pages cost a handful
// of syscalls instead of two per page. Piece contents are never modified;
// a short write resumes at the exact piece and byte offset already copied.
func (w *GuestMemWriter) WriteVec(pieces [][]byte, offs []int64) error {
	w.touched.Store(true)

	for {
		for len(pieces) > 0 && len(pieces[0]) == 0 {
			pieces, offs = pieces[1:], offs[1:]
		}
		if len(pieces) == 0 {
			return nil
		}

		batch := min(len(pieces), iovMaxBatch)

		local := make([]unix.Iovec, 0, batch)
		remote := make([]unix.RemoteIovec, 0, batch)
		// How many bytes of pieces[i] this batch actually delivers. A
		// piece crossing a region edge is trimmed to the edge — the
		// iovec pair lengths stay equal — and its tail is delivered by a
		// later pass against the next region; consuming the walk by the
		// piece's full length here is what would silently skip that tail.
		delivered := make([]int, 0, batch)

		for i := 0; i < batch; i++ {
			piece := pieces[i]
			if len(piece) == 0 {
				batch = i
				break
			}

			host, span, err := w.hostRange(uint64(offs[i]), uint64(len(piece)))
			if err != nil {
				return err
			}

			chunk := piece[:span]
			local = append(local, unix.Iovec{Base: &chunk[0], Len: uint64(len(chunk))})
			remote = append(remote, unix.RemoteIovec{Base: uintptr(host), Len: len(chunk)})
			delivered = append(delivered, len(chunk))
		}

		nw, err := unix.ProcessVMWritev(w.pid, local, remote, 0)
		if err != nil {
			return fmt.Errorf("failed to write guest memory at offset %d: %w", offs[0], err)
		}
		if nw == 0 {
			return fmt.Errorf("short write of guest memory at offset %d", offs[0])
		}

		advance := advanceWritten(pieces[:batch], offs[:batch], delivered, nw)
		pieces, offs = pieces[advance:], offs[advance:]
	}
}

// advanceWritten consumes nw bytes of one writev across a batch whose pieces
// each delivered the byte count in delivered — which, for a piece trimmed
// at a region edge, is less than its full length. It returns how far the
// batch advances, rewriting in place the piece the walk stops at — one cut
// short by the write, or one with an undelivered tail beyond a region
// edge — so the next pass resumes at its first uncopied byte. Pieces past
// that one were already written but stay unconsumed; the next pass simply
// delivers them again, and writing the same content at the same offset is
// idempotent.
func advanceWritten(pieces [][]byte, offs []int64, delivered []int, nw int) (advance int) {
	remaining := nw
	for advance < len(pieces) && remaining > 0 {
		n := min(remaining, delivered[advance])
		if n < len(pieces[advance]) {
			pieces[advance] = pieces[advance][n:]
			offs[advance] += int64(n)

			return advance
		}

		remaining -= n
		advance++
	}

	return advance
}

// hostRange maps a flat memory-file span onto the host address space: the
// host virtual address of off, and how many of max bytes stay inside the
// region holding it.
func (w *GuestMemWriter) hostRange(off uint64, max uint64) (uint64, uint64, error) {
	for _, m := range w.mappings {
		if off < m.Offset || off >= m.Offset+m.Size {
			continue
		}

		avail := m.Offset + m.Size - off

		return m.BaseHostVirtAddr + off - m.Offset, min(avail, max), nil
	}

	return 0, 0, fmt.Errorf("guest memory offset %d is outside every mapped region", off)
}
