//go:build linux

package nbd

import "testing"

func TestCheckKernelRelease(t *testing.T) {
	t.Parallel()

	// Kernels that carry NBD_ATTR_BACKEND_IDENTIFIER (>= 5.14), including the
	// distro suffixes the parser has to skip.
	for _, release := range []string{
		"5.14",
		"5.14.0",
		"5.15.0-107-generic",
		"6.1.158",
		"6.8.0-1018-aws",
	} {
		if err := checkKernelRelease(release); err != nil {
			t.Fatalf("checkKernelRelease(%q) = %v, want nil", release, err)
		}
	}

	for _, release := range []string{
		"4.19.0",
		"5.4.0",
		"5.10.0-26-amd64",
		"5.12.19",
		"5.13",
		"5.13.0",
	} {
		if err := checkKernelRelease(release); err == nil {
			t.Fatalf("checkKernelRelease(%q) = nil, want error", release)
		}
	}

	for _, release := range []string{"", "5", "linux", "x.y.z"} {
		if err := checkKernelRelease(release); err == nil {
			t.Fatalf("checkKernelRelease(%q) = nil, want parse error", release)
		}
	}
}
