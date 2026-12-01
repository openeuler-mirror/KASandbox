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

// sharedMemory is the handler's own writable mapping of a memfd-backed guest memory registered for minor faults. A page
// written here is mapped with UFFDIO_CONTINUE, avoiding the kernel copy of UFFDIO_COPY, 8 bytes at a time on arm64.
type sharedMemory struct {
	fd       int
	pagesize int64
	// mu keeps the mapping alive while pages are being written to it.
	mu      sync.RWMutex
	data    []byte
	pageMu  []sync.Mutex
	written []bool
}

func newSharedMemory(fd int, size, pagesize int64) (*sharedMemory, error) {
	// Without close-on-exec, processes the orchestrator starts would keep the guest memory; not every caller sets it.
	syscall.CloseOnExec(fd)
	data, err := unix.Mmap(fd, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_NORESERVE)
	if err != nil {
		return nil, fmt.Errorf("failed to map shared guest memory: %w", err)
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

// write fills the page at offset with b, or leaves it zero for a nil b, only once: the guest may have changed it since.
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
	// Fault the huge page in first, so running out of huge pages is an error, not a SIGBUS in the copy; fallocate would
	// hold the inode lock of the whole guest memory while it clears the page.
	page := s.data[offset : offset+s.pagesize]
	if err := block.PopulateCopy(page, b); err != nil {
		return fmt.Errorf("failed to fill guest page: %w", err)
	}
	s.written[i] = true

	return nil
}

// forget marks the pages [start, end) not written, once the guest gave them back and they left the memfd.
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
