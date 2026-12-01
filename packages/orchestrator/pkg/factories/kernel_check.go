//go:build linux

package factories

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// kernelsMissingUffdHashFix are the kernel releases, by prefix, that carry
// a08c7193e4f1 ("mm/filemap: remove hugetlb special casing in filemap.c") but
// not 0217c7fb4de4 ("mm/userfaultfd: fix hugetlb fault mutex hash
// calculation"). There UFFDIO_COPY or UFFDIO_CONTINUE and a page fault on the
// same huge page lock different mutexes, which can hang vCPUs for good under
// load. A live patch named klp_uffd_hash that carries 0217c7fb4de4 fixes it as
// well.
var kernelsMissingUffdHashFix = []string{"6.6.0-132."}

const uffdHashLivepatchDir = "/sys/kernel/livepatch/klp_uffd_hash"

// E2B_KERNEL_HAS_UFFD_HASH_FIX=1 states that the running kernel carries
// 0217c7fb4de4 although its release matches kernelsMissingUffdHashFix, as a
// rebuilt kernel that keeps the release string does. The release check is
// then skipped. The klp_uffd_hash live patch must not be active on such a
// kernel: it would scale the index a second time and bring the mismatch back,
// so the check fails when it is. Off by default.
var kernelHasUffdHashFix = os.Getenv("E2B_KERNEL_HAS_UFFD_HASH_FIX") == "1"

// checkUffdHashFix returns an error when the kernel release needs the
// klp_uffd_hash live patch and read, which reads a file of the patch's sysfs
// directory, does not report it enabled with its transition over. During the
// transition some tasks still run the old hash. With hasFix the release is
// not checked, and the error is that the live patch is enabled.
func checkUffdHashFix(release string, hasFix bool, read func(name string) ([]byte, error)) error {
	if hasFix {
		enabled, err := read("enabled")
		if err == nil && bytes.Equal(bytes.TrimSpace(enabled), []byte("1")) {
			return fmt.Errorf("kernel %s is declared to carry the hugetlb fault mutex fix 0217c7fb4de4 but the klp_uffd_hash live patch is enabled; together they hash huge page indexes twice", release)
		}

		return nil
	}

	needed := false
	for _, prefix := range kernelsMissingUffdHashFix {
		if strings.HasPrefix(release, prefix) {
			needed = true

			break
		}
	}
	if !needed {
		return nil
	}

	enabled, err := read("enabled")
	if err == nil && bytes.Equal(bytes.TrimSpace(enabled), []byte("1")) {
		transition, terr := read("transition")
		if terr != nil || !bytes.Equal(bytes.TrimSpace(transition), []byte("1")) {
			return nil
		}
		err = errors.New("live patch transition is still running")
	}
	if err == nil {
		err = errors.New("live patch is not enabled")
	}

	return fmt.Errorf("kernel %s lacks the hugetlb fault mutex fix 0217c7fb4de4 and the klp_uffd_hash live patch is not active (%w)", release, err)
}

// checkRunningKernelUffdHashFix returns why the running kernel needs the
// klp_uffd_hash live patch while it is not active, or, with
// E2B_KERNEL_HAS_UFFD_HASH_FIX, that the patch is active on a kernel declared
// to carry the fix, and nil otherwise. The node
// then keeps guest memory private and installs pages with UFFDIO_COPY: the
// memfd backend and uffd-minor stay off whatever their flags say, since both
// can hang a vCPU on such a kernel (see sandbox.SetSharedGuestMemoryCheck).
// Pause then reads guest memory from the Firecracker process. Nothing is
// logged here: with both flags off, the default, the node needs nothing.
func checkRunningKernelUffdHashFix() error {
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		// An unknown release matches no affected kernel.
		release = nil
	}

	return checkUffdHashFix(strings.TrimSpace(string(release)), kernelHasUffdHashFix, func(name string) ([]byte, error) {
		return os.ReadFile(filepath.Join(uffdHashLivepatchDir, name))
	})
}
