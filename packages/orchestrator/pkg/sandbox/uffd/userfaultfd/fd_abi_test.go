//go:build linux

package userfaultfd

import (
	"testing"
	"unsafe"
)

// fd.go defines the write-protect API and the minor fault flag itself when the
// uapi headers are older than Linux 5.7 / 5.13. Whichever definition is used,
// the values must match the kernel ABI (include/uapi/linux/userfaultfd.h).
func TestUffdABIConstants(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		got  uint64
		want uint64
	}{
		{"UFFDIO_COPY_MODE_WP", uint64(UFFDIO_COPY_MODE_WP), 1 << 1},
		{"UFFDIO_WRITEPROTECT_MODE_WP", uint64(UFFDIO_WRITEPROTECT_MODE_WP), 1 << 0},
		// _IOWR(0xAA, 0x06, struct uffdio_writeprotect): read|write, size 24.
		{"UFFDIO_WRITEPROTECT", uint64(UFFDIO_WRITEPROTECT), 0xc018aa06},
		{"UFFD_PAGEFAULT_FLAG_WP", uint64(UFFD_PAGEFAULT_FLAG_WP), 1 << 1},
		{"UFFD_PAGEFAULT_FLAG_MINOR", uint64(UFFD_PAGEFAULT_FLAG_MINOR), 1 << 2},
		{"UFFD_FEATURE_EVENT_REMOVE", uint64(UFFD_FEATURE_EVENT_REMOVE), 1 << 3},
		{"sizeof(struct uffdio_writeprotect)", uint64(unsafe.Sizeof(UffdioWriteProtect{})), 24},
	}

	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s = %#x, want %#x", c.name, c.got, c.want)
		}
	}
}
