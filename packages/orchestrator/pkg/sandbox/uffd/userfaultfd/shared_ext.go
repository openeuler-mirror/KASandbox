package userfaultfd

import (
	"errors"
	"fmt"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/orchestrator/pkg/sandbox/block"
)

var errSharedMemoryClosed = errors.New("shared guest memory is closed")

// sharedMemory is the handler's own writable mapping of the guest memory, when
// Firecracker backs it with a memfd and registers it for minor faults. A page
// is written here once and mapped into the guest with UFFDIO_CONTINUE, which
// avoids the kernel copy of UFFDIO_COPY that reads user memory 8 bytes at a
// time on arm64.
type sharedMemory struct {
	fd       int
	pagesize int64

	// mu keeps the mapping alive while pages are being written to it.
	mu   sync.RWMutex
	data []byte

	pageMu  []sync.Mutex
	written []bool
}

func newSharedMemory(fd int, size, pagesize int64) (*sharedMemory, error) {
	// Without close-on-exec the processes started by the orchestrator would
	// keep the guest memory alive. The caller dups the memfd with it already;
	// set it again for callers that do not.
	syscall.CloseOnExec(fd)

	// Without MAP_NORESERVE: the guest memory is reserved in the huge page
	// pool up front, or the resume is refused (block.ErrHugePagesExhausted).
	data, err := unix.Mmap(fd, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("failed to map shared guest memory: %w", block.HugePagesRefusal(err))
	}

	pages := size / pagesize

	return &sharedMemory{
		fd:       fd,
		pagesize: pagesize,
		data:     data,
		pageMu:   make([]sync.Mutex, pages),
		written:  make([]bool, pages),
	}, nil
}

// write puts the page content at offset into the guest memory, or leaves the
// page zero for a nil b. A page is written only once, as the guest may have
// changed it since it was mapped.
func (s *sharedMemory) write(offset int64, b []byte) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.data == nil {
		return errSharedMemoryClosed
	}

	i := offset / s.pagesize

	s.pageMu[i].Lock()
	defer s.pageMu[i].Unlock()

	if s.written[i] {
		return nil
	}

	// Fault the huge page in first, so running out of huge pages is an error
	// here and not a SIGBUS in the copy. fallocate would hold the inode lock of
	// the whole guest memory while it clears the page, so the pages of a
	// sandbox could not be filled in parallel.
	page := s.data[offset : offset+s.pagesize]
	if err := block.PopulateCopy(page, b); err != nil {
		return fmt.Errorf("failed to fill guest page: %w", err)
	}
	s.written[i] = true

	return nil
}

// forget marks the pages [start, end) as not written, after the guest gave
// them back and they were removed from the memfd.
func (s *sharedMemory) forget(start, end uint32) {
	for i := start; i < end && int(i) < len(s.written); i++ {
		s.pageMu[i].Lock()
		s.written[i] = false
		s.pageMu[i].Unlock()
	}
}

func (s *sharedMemory) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.data == nil {
		return nil
	}

	err := unix.Munmap(s.data)
	s.data = nil

	return errors.Join(err, unix.Close(s.fd))
}
