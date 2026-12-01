//go:build linux

package factories

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckUffdHashFix(t *testing.T) {
	const affected = "6.6.0-132.0.0.111.oe2403sp3.aarch64"
	// state reports the patch's enabled and transition files; an empty
	// transition stands for a kernel without that file.
	state := func(enabled, transition string) func(string) ([]byte, error) {
		return func(name string) ([]byte, error) {
			if name == "transition" {
				if transition == "" {
					return nil, os.ErrNotExist
				}

				return []byte(transition), nil
			}

			return []byte(enabled), nil
		}
	}
	missing := func(string) ([]byte, error) { return nil, os.ErrNotExist }

	assert.NoError(t, checkUffdHashFix("6.6.0-145.0.0.124.oe2403sp3.aarch64", false, missing))
	assert.NoError(t, checkUffdHashFix(affected, false, state("1\n", "0\n")))
	assert.NoError(t, checkUffdHashFix(affected, false, state("1\n", "")))
	assert.ErrorContains(t, checkUffdHashFix(affected, false, state("1\n", "1\n")), "transition")
	assert.Error(t, checkUffdHashFix(affected, false, state("0\n", "0\n")))
	require.ErrorIs(t, checkUffdHashFix(affected, false, missing), os.ErrNotExist)

	// E2B_KERNEL_HAS_UFFD_HASH_FIX: the release is not checked, and the live
	// patch must not be enabled.
	assert.NoError(t, checkUffdHashFix(affected, true, missing))
	assert.NoError(t, checkUffdHashFix(affected, true, state("0\n", "0\n")))
	assert.ErrorContains(t, checkUffdHashFix(affected, true, state("1\n", "0\n")), "twice")
	assert.ErrorContains(t, checkUffdHashFix(affected, true, state("1\n", "1\n")), "twice")
}
