//go:build linux

package block

import "syscall"

// diskBytesFreed is what deleting a cache file frees on disk, the size FileSize
// reports to the disk-pressure eviction: its blocks, or nothing while another
// name links the same inode. E2B_FS_STORE_LINK stores a memfile diff as a link
// to its cache file, and evicting the cache then only drops a name.
func diskBytesFreed(st *syscall.Stat_t) int64 {
	if st.Nlink > 1 {
		return 0
	}

	// Per POSIX (and Linux man 2 stat), st_blocks is always reported in
	// 512-byte units, regardless of the underlying filesystem's block size.
	const stBlockSize = 512

	return st.Blocks * stBlockSize
}
