// Copyright 2026 Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

//! Utilities for reading /proc/self/pagemap to track dirty pages.

#![allow(clippy::cast_possible_wrap)]

use std::fs::File;
use std::os::unix::fs::FileExt;
use std::os::unix::io::AsRawFd;

use crate::arch::host_page_size;

const PAGEMAP_ENTRY_SIZE: usize = 8;

/// Errors related to pagemap operations
#[derive(Debug, thiserror::Error, displaydoc::Display)]
pub enum PagemapError {
    /// Failed to open /proc/self/pagemap: {0}
    OpenPagemap(#[source] std::io::Error),
    /// Failed to read pagemap entry: {0}
    ReadEntry(#[source] std::io::Error),
    /// Failed to open /proc/self/clear_refs: {0}
    OpenClearRefs(#[source] std::io::Error),
    /// Failed to clear soft-dirty bits: {0}
    ClearSoftDirty(#[source] std::io::Error),
}

/// Represents a single entry in /proc/pid/pagemap.
///
/// Each virtual page has an 8-byte entry with the following layout:
/// - Bits 0-54:  Page frame number (PFN) if present
/// - Bit 55:     Page is soft-dirty (written to since last clear)
/// - Bit 56:     Page is exclusively mapped
/// - Bit 57:     Page is write-protected via userfaultfd
/// - Bit 58:     Unused
/// - Bit 59-60:  Unused
/// - Bit 61:     Page is file-page or shared-anon
/// - Bit 62:     Page is swapped
/// - Bit 63:     Page is present in RAM
#[derive(Debug, Clone, Copy)]
pub struct PagemapEntry {
    raw: u64,
}

impl PagemapEntry {
    /// Create a PagemapEntry from bytes (little-endian)
    pub fn from_bytes(bytes: [u8; 8]) -> Self {
        Self {
            raw: u64::from_ne_bytes(bytes),
        }
    }

    /// Check if page is write-protected via userfaultfd
    pub fn is_write_protected(&self) -> bool {
        (self.raw & (1u64 << 57)) != 0
    }

    /// Check if page is swapped out (bit 62)
    pub fn is_swapped(&self) -> bool {
        (self.raw & (1u64 << 62)) != 0
    }

    /// Check if page is present in RAM (bit 63)
    pub fn is_present(&self) -> bool {
        (self.raw & (1u64 << 63)) != 0
    }
}

/// Reader for /proc/self/pagemap
#[derive(Debug)]
pub struct PagemapReader {
    pagemap_fd: File,
}

impl PagemapReader {
    /// Create a new PagemapReader
    pub fn new(_page_size: usize) -> Result<Self, PagemapError> {
        let pagemap_fd = File::open("/proc/self/pagemap").map_err(PagemapError::OpenPagemap)?;

        Ok(Self { pagemap_fd })
    }

    /// Check if a single page is dirty (write-protected bit cleared).
    ///
    /// Checks the first host page (4K) of the guest page at the given address.
    /// For huge pages, all host pages within the huge page typically have the same
    /// dirty status, so sampling the first is sufficient.
    ///
    /// # Arguments
    /// * `virt_addr` - Virtual address of the page to check
    ///
    /// # Returns
    /// True if the page is present and write-protected bit is cleared (dirty).
    pub fn is_page_dirty(&self, virt_addr: usize) -> Result<bool, PagemapError> {
        // Pagemap always uses host (4K) page size
        let host_page_size = host_page_size();

        // Calculate offset for this virtual page (using host page size)
        let host_vpn = virt_addr / host_page_size;
        let offset = (host_vpn * PAGEMAP_ENTRY_SIZE) as i64;

        let mut entry_bytes = [0u8; 8];

        // SAFETY: pread is safe as long as the fd is valid and the buffer is properly sized
        let ret = unsafe {
            libc::pread(
                self.pagemap_fd.as_raw_fd(),
                entry_bytes.as_mut_ptr().cast(),
                PAGEMAP_ENTRY_SIZE,
                offset,
            )
        };

        if ret != PAGEMAP_ENTRY_SIZE as isize {
            return Err(PagemapError::ReadEntry(std::io::Error::last_os_error()));
        }

        let entry = PagemapEntry::from_bytes(entry_bytes);

        // Page must be present and the write_protected bit cleared (indicating it was written to)
        Ok(entry.is_present() && !entry.is_write_protected())
    }

    /// Which host pages of an anonymous mapping hold memory, in RAM or swapped out.
    pub fn populated_pages(&self, virt_addr: usize, len: usize) -> Result<Vec<u64>, PagemapError> {
        let host_page_size = host_page_size();
        let nr_pages = len / host_page_size;
        let mut entries = vec![0u8; nr_pages * PAGEMAP_ENTRY_SIZE];
        let offset = (virt_addr / host_page_size * PAGEMAP_ENTRY_SIZE) as u64;
        self.pagemap_fd
            .read_exact_at(&mut entries, offset)
            .map_err(PagemapError::ReadEntry)?;

        let mut bitmap = vec![0u64; nr_pages.div_ceil(64)];
        for (page, bytes) in entries.chunks_exact(PAGEMAP_ENTRY_SIZE).enumerate() {
            let entry = PagemapEntry::from_bytes(bytes.try_into().unwrap());
            if entry.is_present() || entry.is_swapped() {
                bitmap[page / 64] |= 1u64 << (page % 64);
            }
        }
        Ok(bitmap)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_populated_pages() {
        let page = host_page_size();
        let len = 70 * page;
        // SAFETY: a new private mapping, checked below and unmapped at the end.
        let addr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                len,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_PRIVATE | libc::MAP_ANONYMOUS,
                -1,
                0,
            )
        };
        assert_ne!(addr, libc::MAP_FAILED);
        let base = addr as usize;
        let reader = PagemapReader::new(page).unwrap();
        assert_eq!(reader.populated_pages(base, len).unwrap(), vec![0, 0]);
        for i in [0, 1, 63, 64, 69] {
            // SAFETY: the page is inside the mapping.
            unsafe { std::ptr::write_volatile((base + i * page) as *mut u8, 1) };
        }
        // A page that was only read is populated as well, one that was discarded is not.
        // SAFETY: the pages are inside the mapping.
        unsafe {
            std::ptr::read_volatile((base + 5 * page) as *const u8);
            let r = libc::madvise((base + page) as *mut libc::c_void, page, libc::MADV_DONTNEED);
            assert_eq!(r, 0);
        }
        assert_eq!(
            reader.populated_pages(base, len).unwrap(),
            vec![1 | 1 << 5 | 1 << 63, 1 | 1 << 5]
        );
        // Bit 0 is the page at the address given.
        assert_eq!(
            reader.populated_pages(base + 63 * page, 7 * page).unwrap(),
            vec![0b1000011]
        );
        // SAFETY: nothing uses the mapping any more.
        assert_eq!(unsafe { libc::munmap(addr, len) }, 0);
    }
}
