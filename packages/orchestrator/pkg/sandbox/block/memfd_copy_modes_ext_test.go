//go:build linux

package block

import (
	"context"
	"os"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/e2b-dev/infra/packages/shared/pkg/storage/header"
)

// The memfd export copy as the production configuration runs it
// (E2B_MEMFD_COPY_PWRITE=1, E2B_MEMFD_COPY_SPLICE=1,
// E2B_MEMFD_COPY_SPLICE_MAX=10): the other tests only run the default copy
// through the mapping, so the pwrite and splice branches, the fallback from
// splice to pwrite and a full disk were never executed by a unit test.

func setMemfdCopyMode(t *testing.T, pwrite, splice bool, spliceMax int64) {
	t.Helper()
	op, os, om := memfdCopyPwrite, memfdCopySplice, memfdCopySpliceMax
	t.Cleanup(func() { memfdCopyPwrite, memfdCopySplice, memfdCopySpliceMax = op, os, om })
	memfdCopyPwrite, memfdCopySplice, memfdCopySpliceMax = pwrite, splice, spliceMax
}

// Every copy mode produces the same packed cache: a run longer than one 16 MiB
// segment, a run starting past zero, and single blocks.
//
//nolint:paralleltest // replaces the package's copy switches
func TestMemfdExportEveryCopyMode(t *testing.T) {
	blockSize := int64(header.HugepageSize)
	for _, mode := range []struct {
		name           string
		pwrite, splice bool
		max            int64
		inFlight       int64
	}{
		{"mmap", false, false, 0, 0},
		{"pwrite", true, false, 0, 0},
		{"splice", false, true, 0, 0},
		{"splice+pwrite", true, true, 10, 0},
		{"splice over its bound falls back to pwrite", true, true, 10, 50},
	} {
		t.Run(mode.name, func(t *testing.T) {
			setMemfdCopyMode(t, mode.pwrite, mode.splice, mode.max)
			memfdExportsInFlight.Add(mode.inFlight)
			defer memfdExportsInFlight.Add(-mode.inFlight)

			memfd, expected := newTestMemfd(t, blockSize*40)
			dirty := roaring.New()
			dirty.AddRange(1, 20) // more than one segment
			dirty.Add(22)
			dirty.AddRange(30, 33)

			cache, err := NewCacheFromMemfdAsync(t.Context(), blockSize, t.TempDir()+"/cache", memfd, dirty)
			require.NoError(t, err)
			t.Cleanup(func() { _ = cache.Close() })
			require.NoError(t, cache.Wait(t.Context()))

			var off int64
			for _, b := range dirty.ToArray() {
				got := make([]byte, blockSize)
				_, err := cache.ReadAt(got, off)
				require.NoError(t, err)
				require.Equal(t, expected[int64(b)*blockSize:int64(b+1)*blockSize], got, "block %d", b)
				off += blockSize
			}
		})
	}
}

// A full disk fails the copy with ENOSPC, in every mode that writes through the
// file, instead of a cache that reads as zeros, and no failed segment is
// marked cached. The mapping copy would take SIGBUS instead, which is why it
// is not run here.
//
//nolint:paralleltest // replaces the package's copy switches
func TestMemfdExportFullDisk(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skipf("no /dev/full on this host: %v", err)
	}
	blockSize := int64(header.HugepageSize)
	for _, mode := range []struct {
		name           string
		pwrite, splice bool
	}{
		{"pwrite", true, false},
		{"splice then pwrite", true, true},
		{"splice alone also falls back to pwrite", false, true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			setMemfdCopyMode(t, mode.pwrite, mode.splice, 0)

			memfd, _ := newTestMemfd(t, blockSize*20)
			t.Cleanup(func() { _ = memfd.Close() })
			dirty := roaring.New()
			dirty.AddRange(0, 18)

			dir := t.TempDir()
			cache, err := NewCache(int64(dirty.GetCardinality())*blockSize, blockSize, dir+"/cache", false)
			require.NoError(t, err)
			t.Cleanup(func() { _ = cache.Close() })
			// /dev/full answers every write with ENOSPC, as a full cache disk.
			// The cache writes through a link to it: Cache.Close removes its
			// file, and run as root it removed the device node itself.
			full := dir + "/full"
			require.NoError(t, os.Symlink("/dev/full", full))
			cache.filePath = full

			err = copyFromMemfdSegments(context.Background(), cache, memfd, dirty, blockSize)
			require.ErrorIs(t, err, unix.ENOSPC)
			require.False(t, cache.isCached(0, int64(dirty.GetCardinality())*blockSize),
				"a failed copy must not mark the whole cache as cached")

			// The export marks it as a failed export, which the upload does
			// not retry (memfd_export_err_ext.go).
			require.ErrorIs(t, exportFailure(t.Context(), cache.filePath, err), ErrMemoryExportFailed)
		})
	}
}
