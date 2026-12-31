// Copyright 2018 Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0
//
// Portions Copyright 2017 The Chromium OS Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the THIRD-PARTY file.

use std::collections::HashMap;
use std::fs::OpenOptions;
use std::io::Write;
use std::os::fd::AsRawFd;
use std::path::Path;
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::{Arc, Mutex, MutexGuard};

#[cfg(target_arch = "x86_64")]
use kvm_bindings::KVM_IRQCHIP_IOAPIC;
use kvm_bindings::{
    KVM_IRQ_ROUTING_IRQCHIP, KVM_IRQ_ROUTING_MSI, KVM_MSI_VALID_DEVID, KvmIrqRouting,
    kvm_irq_routing_entry, kvm_userspace_memory_region,
};
use kvm_ioctls::VmFd;
use log::debug;
use serde::{Deserialize, Serialize};
use vmm_sys_util::errno;
use vmm_sys_util::eventfd::EventFd;

pub use crate::arch::{ArchVm as Vm, ArchVmError, VmState};
use crate::arch::{GSI_MSI_END, host_page_size};
use crate::logger::{error, info};
use crate::pci::{DeviceRelocation, DeviceRelocationError, PciDevice};
use crate::persist::CreateSnapshotError;
use crate::utils::pagemap::{PagemapError, PagemapReader};
use crate::vmm_config::snapshot::SnapshotType;
use crate::vstate::bus::Bus;
use crate::vstate::interrupts::{InterruptError, MsixVector, MsixVectorConfig, MsixVectorGroup};
use crate::vstate::memory::{
    Bitmap, GuestMemory, GuestMemoryExtension, GuestMemoryMmap, GuestMemoryRegion,
    GuestMemorySlot, GuestMemoryState, GuestRegionMmap, GuestRegionMmapExt, MemoryError,
};
use crate::vstate::resources::ResourceAllocator;
use crate::vstate::vcpu::VcpuError;
use crate::{DirtyBitmap, Vcpu, mem_size_mib};

#[derive(Debug, Serialize, Deserialize)]
/// A struct representing an interrupt line used by some device of the microVM
pub struct RoutingEntry {
    entry: kvm_irq_routing_entry,
    masked: bool,
}

/// Architecture independent parts of a VM.
#[derive(Debug)]
pub struct VmCommon {
    /// The KVM file descriptor used to access this Vm.
    pub fd: VmFd,
    max_memslots: u32,
    /// The guest memory of this Vm.
    pub guest_memory: GuestMemoryMmap,
    /// Active dirty tracking backend; runtime-only, never serialized.
    pub dirty_tracking: DirtyTrackingBackend,
    /// Dirty pages since boot/load for the original direct-mem exporter.
    /// Independent of checkpoint epochs; runtime-only, never serialized.
    direct_mem_dirty: Mutex<DirtyBitmap>,
    next_kvm_slot: AtomicU32,
    /// Interrupts used by Vm's devices
    pub interrupts: Mutex<HashMap<u32, RoutingEntry>>,
    /// Allocator for VM resources
    pub resource_allocator: Mutex<ResourceAllocator>,
    /// MMIO bus
    pub mmio_bus: Arc<Bus>,
}

/// How dirty pages are being tracked for a Vm. Reported through the instance
/// info so the orchestrator can gate rollback-capable sandboxes on hardware
/// tracking instead of discovering a silent downgrade in a latency graph.
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq)]
pub enum DirtyTrackingBackend {
    /// Dirty page tracking is not armed.
    #[default]
    Off,
    /// KVM write-protection tracking: every clean page's first write takes a
    /// VM exit.
    KvmWriteProtect,
    /// ARM HDBSS hardware dirty state tracking: the CPU records dirty pages
    /// on its own, no write-protection exits.
    Hdbss,
}

impl DirtyTrackingBackend {
    /// Stable string form, used in the instance info response.
    pub fn as_str(self) -> &'static str {
        match self {
            DirtyTrackingBackend::Off => "off",
            DirtyTrackingBackend::KvmWriteProtect => "kvm-wp",
            DirtyTrackingBackend::Hdbss => "hdbss",
        }
    }
}

/// Errors associated with the wrappers over KVM ioctls.
/// Needs `rustfmt::skip` to make multiline comments work
#[rustfmt::skip]
#[derive(Debug, thiserror::Error, displaydoc::Display)]
pub enum VmError {
    /// Required HDBSS backend could not be enabled: {0}
    HdbssRequired(vmm_sys_util::errno::Error),
    /// FC_HDBSS_DISABLE and FC_HDBSS_REQUIRED are both set; unset one
    HdbssConflict,
    /// Invalid FC_DIRTY_TRACKING configuration: {0}
    DirtyTrackingConfig(String),
    /// Cannot set the memory regions: {0}
    SetUserMemoryRegion(kvm_ioctls::Error),
    /// Failed to create VM: {0}
    CreateVm(kvm_ioctls::Error),
    /// Failed to get KVM's dirty log: {0}
    GetDirtyLog(kvm_ioctls::Error),
    /// {0}
    Arch(#[from] ArchVmError),
    /// Error during eventfd operations: {0}
    EventFd(std::io::Error),
    /// Failed to create vcpu: {0}
    CreateVcpu(VcpuError),
    /// The number of configured slots is bigger than the maximum reported by KVM: {0}
    NotEnoughMemorySlots(u32),
    /// Failed to add a memory region: {0}
    InsertRegion(#[from] vm_memory::GuestRegionCollectionError),
    /// Error looking for data in the guest memory memfd: {0}
    SeekMemfd(vmm_sys_util::errno::Error),
    /// Error calling mincore: {0}
    Mincore(vmm_sys_util::errno::Error),
    /// Pagemap error: {0}
    Pagemap(#[from] PagemapError),
    /// ResourceAllocator error: {0}
    ResourceAllocator(#[from] vm_allocator::Error),
    /// MemoryError error: {0}
    MemoryError(#[from] MemoryError),
}

/// The backend the unified dirty-tracking switch asks for.
#[cfg(target_arch = "aarch64")]
enum DirtyTrackingChoice {
    Auto,
    Hardware,
    Software,
    Off,
}

/// Reads the single dirty-tracking switch that the orchestrator and
/// Firecracker honor alike. `None`: unset — or an unrecognized value,
/// which is ignored as if unset and logged, the tolerance the legacy
/// pair has always spelled; a typo must not cost the node its sandboxes.
/// Trimmed and lowercased exactly the way the orchestrator parses it, so
/// one .env line cannot mean different things to the two readers.
#[cfg(target_arch = "aarch64")]
fn dirty_tracking_choice() -> Option<DirtyTrackingChoice> {
    let raw = match std::env::var("FC_DIRTY_TRACKING") {
        Ok(raw) => raw,
        Err(_) => return None,
    };

    match raw.trim().to_lowercase().as_str() {
        "auto" => Some(DirtyTrackingChoice::Auto),
        "hardware" => Some(DirtyTrackingChoice::Hardware),
        "software" => Some(DirtyTrackingChoice::Software),
        "off" => Some(DirtyTrackingChoice::Off),
        _ => {
            error!(
                "FC_DIRTY_TRACKING={raw:?} is not one of auto, hardware, software, off; \
                 ignored as if unset, the legacy FC_HDBSS_* switches decide"
            );
            None
        }
    }
}

/// Contains Vm functions that are usable across CPU architectures
impl Vm {
    /// Returns how dirty pages are being tracked for this Vm.
    pub fn dirty_tracking(&self) -> DirtyTrackingBackend {
        self.common.dirty_tracking
    }

    /// Decides and arms the dirty-tracking backend, after guest memory has
    /// been registered. Must be called on every path that brings a Vm up —
    /// boot and snapshot load alike, since e2b sandboxes only ever come up
    /// through the latter.
    ///
    /// On aarch64 hosts with HDBSS support the hardware does the tracking;
    /// where it cannot be enabled the Vm silently falls back to KVM's
    /// write-protection tracking unless the choice demands otherwise.
    ///
    /// `FC_DIRTY_TRACKING` is the single switch the orchestrator and this
    /// process read alike: `software` skips the hardware attempt outright,
    /// `hardware` requires it, `auto` tries it and falls back — set, it
    /// overrides the legacy `FC_HDBSS_DISABLE`/`FC_HDBSS_REQUIRED` pair,
    /// which keeps its old meaning (mutual-exclusion error included) when
    /// it is absent. `off` never reaches here armed, because the
    /// orchestrator that read it does not arm tracking; arriving anyway
    /// means the two sides read different configurations, which fails the
    /// VM instead of guessing. An unrecognized value instead reads as
    /// unset, with the misspelling logged — the tolerance the legacy pair
    /// has always spelled.
    ///
    /// The distinction is invisible in results — both feed the same
    /// `KVM_GET_DIRTY_LOG` bitmap — and only shows as per-page write exits,
    /// which is exactly why a rollback deployment wants to fail fast instead.
    pub fn setup_dirty_tracking(&mut self) -> Result<(), VmError> {
        let armed = self
            .guest_memory()
            .iter()
            .any(|region| region.bitmap().is_some());

        if !armed {
            self.common.dirty_tracking = DirtyTrackingBackend::Off;

            return Ok(());
        }

        #[cfg(target_arch = "aarch64")]
        {
            // An unrecognized value already read as unset and logged its
            // misspelling; the legacy pair decides under it.
            let choice = dirty_tracking_choice();

            let (required, disabled, why) = match choice {
                // software: skip the hardware attempt even where HDBSS
                // works — the setting for a host without it that wants
                // incremental checkpoints anyway.
                Some(DirtyTrackingChoice::Software) => (false, true, "FC_DIRTY_TRACKING=software"),
                // hardware: the hardware backend or a hard error, never a
                // silent write-protect downgrade.
                Some(DirtyTrackingChoice::Hardware) => (true, false, "FC_DIRTY_TRACKING=hardware"),
                // auto: try the hardware, fall back if the host has none.
                Some(DirtyTrackingChoice::Auto) => (false, false, ""),
                // The orchestrator honors `off` by not arming tracking, so
                // an armed bitmap here means the two sides read different
                // configurations. Fail rather than serve incremental
                // snapshots from a config nobody can name.
                Some(DirtyTrackingChoice::Off) => {
                    return Err(VmError::DirtyTrackingConfig(String::from(
                        "off, but tracking was armed — the orchestrator and \
                         Firecracker read different configurations",
                    )));
                }
                None => {
                    // The legacy pair. FC_HDBSS_DISABLE forces the
                    // write-protect backend even where HDBSS works — A/B-ing
                    // its cost, or dodging a misbehaving implementation.
                    // Parsed like FC_HDBSS_REQUIRED ("true"/"1"); both set
                    // demand opposite things, which is an error, not a guess.
                    let disabled = std::env::var("FC_HDBSS_DISABLE")
                        .map(|v| v == "true" || v == "1")
                        .unwrap_or(false);
                    let required = std::env::var("FC_HDBSS_REQUIRED")
                        .map(|v| v == "true" || v == "1")
                        .unwrap_or(false);

                    (required, disabled, "FC_HDBSS_DISABLE")
                }
            };

            if disabled {
                if required {
                    return Err(VmError::HdbssConflict);
                }

                info!("HDBSS disabled by {why}, using KVM write-protect dirty tracking");
                self.common.dirty_tracking = DirtyTrackingBackend::KvmWriteProtect;

                return Ok(());
            }

            // Buffer order: 1 => two pages (8 KiB) per vCPU, the kernel
            // default. Sized up via env for write-heavy workloads where the
            // buffer overflow path would eat the gain.
            let order = std::env::var("FC_HDBSS_ORDER")
                .ok()
                .and_then(|v| v.parse::<u64>().ok())
                .unwrap_or(1);

            match self.enable_hdbss(order) {
                Ok(()) => {
                    info!("HDBSS enabled (buffer order {order})");
                    self.common.dirty_tracking = DirtyTrackingBackend::Hdbss;
                }
                Err(err) if required => {
                    return Err(VmError::HdbssRequired(err));
                }
                Err(err) => {
                    info!(
                        "HDBSS unavailable, falling back to KVM write-protect dirty tracking: \
                         {err} (errno {})",
                        err.errno()
                    );
                    self.common.dirty_tracking = DirtyTrackingBackend::KvmWriteProtect;
                }
            }
        }

        #[cfg(target_arch = "x86_64")]
        {
            self.common.dirty_tracking = DirtyTrackingBackend::KvmWriteProtect;
        }

        Ok(())
    }

    /// Create a KVM VM
    pub fn create_common(kvm: &crate::vstate::kvm::Kvm) -> Result<VmCommon, VmError> {
        // It is known that KVM_CREATE_VM occasionally fails with EINTR on heavily loaded machines
        // with many VMs.
        //
        // The behavior itself that KVM_CREATE_VM can return EINTR is intentional. This is because
        // the KVM_CREATE_VM path includes mm_take_all_locks() that is CPU intensive and all CPU
        // intensive syscalls should check for pending signals and return EINTR immediately to allow
        // userland to remain interactive.
        // https://lists.nongnu.org/archive/html/qemu-devel/2014-01/msg01740.html
        //
        // However, it is empirically confirmed that, even though there is no pending signal,
        // KVM_CREATE_VM returns EINTR.
        // https://lore.kernel.org/qemu-devel/8735e0s1zw.wl-maz@kernel.org/
        //
        // To mitigate it, QEMU does an infinite retry on EINTR that greatly improves reliabiliy:
        // - https://github.com/qemu/qemu/commit/94ccff133820552a859c0fb95e33a539e0b90a75
        // - https://github.com/qemu/qemu/commit/bbde13cd14ad4eec18529ce0bf5876058464e124
        //
        // Similarly, we do retries up to 5 times. Although Firecracker clients are also able to
        // retry, they have to start Firecracker from scratch. Doing retries in Firecracker makes
        // recovery faster and improves reliability.
        const MAX_ATTEMPTS: u32 = 5;
        let mut attempt = 1;
        let fd = loop {
            match kvm.fd.create_vm() {
                Ok(fd) => break fd,
                Err(e) if e.errno() == libc::EINTR && attempt < MAX_ATTEMPTS => {
                    info!("Attempt #{attempt} of KVM_CREATE_VM returned EINTR");
                    // Exponential backoff (1us, 2us, 4us, and 8us => 15us in total)
                    std::thread::sleep(std::time::Duration::from_micros(2u64.pow(attempt - 1)));
                }
                Err(e) => return Err(VmError::CreateVm(e)),
            }

            attempt += 1;
        };

        Ok(VmCommon {
            dirty_tracking: DirtyTrackingBackend::default(),
            direct_mem_dirty: Mutex::new(HashMap::new()),
            fd,
            max_memslots: kvm.max_nr_memslots(),
            guest_memory: GuestMemoryMmap::default(),
            next_kvm_slot: AtomicU32::new(0),
            interrupts: Mutex::new(HashMap::with_capacity(GSI_MSI_END as usize + 1)),
            resource_allocator: Mutex::new(ResourceAllocator::new()),
            mmio_bus: Arc::new(Bus::new()),
        })
    }

    /// Creates the specified number of [`Vcpu`]s.
    ///
    /// The returned [`EventFd`] is written to whenever any of the vcpus exit.
    pub fn create_vcpus(&mut self, vcpu_count: u8) -> Result<(Vec<Vcpu>, EventFd), VmError> {
        self.arch_pre_create_vcpus(vcpu_count)?;

        let exit_evt = EventFd::new(libc::EFD_NONBLOCK).map_err(VmError::EventFd)?;

        let mut vcpus = Vec::with_capacity(vcpu_count as usize);
        for cpu_idx in 0..vcpu_count {
            let exit_evt = exit_evt.try_clone().map_err(VmError::EventFd)?;
            let vcpu = Vcpu::new(cpu_idx, self, exit_evt).map_err(VmError::CreateVcpu)?;
            vcpus.push(vcpu);
        }

        self.arch_post_create_vcpus(vcpu_count)?;

        Ok((vcpus, exit_evt))
    }

    /// Reserves the next `slot_cnt` contiguous kvm slot ids and returns the first one
    pub fn next_kvm_slot(&self, slot_cnt: u32) -> Option<u32> {
        let next = self
            .common
            .next_kvm_slot
            .fetch_add(slot_cnt, Ordering::Relaxed);
        if self.common.max_memslots <= next {
            None
        } else {
            Some(next)
        }
    }

    pub(crate) fn set_user_memory_region(
        &self,
        region: kvm_userspace_memory_region,
    ) -> Result<(), VmError> {
        // SAFETY: Safe because the fd is a valid KVM file descriptor.
        unsafe {
            self.fd()
                .set_user_memory_region(region)
                .map_err(VmError::SetUserMemoryRegion)
        }
    }

    fn register_memory_region(&mut self, region: Arc<GuestRegionMmapExt>) -> Result<(), VmError> {
        let new_guest_memory = self
            .common
            .guest_memory
            .insert_region(Arc::clone(&region))?;

        region
            .slots()
            .try_for_each(|(ref slot, plugged)| match plugged {
                // if the slot is plugged, add it to kvm user memory regions
                true => self.set_user_memory_region(slot.into()),
                // if the slot is not plugged, protect accesses to it
                false => slot.protect(true).map_err(VmError::MemoryError),
            })?;

        self.common.guest_memory = new_guest_memory;

        Ok(())
    }

    /// Register a list of new memory regions to this [`Vm`].
    pub fn register_dram_memory_regions(
        &mut self,
        regions: Vec<GuestRegionMmap>,
    ) -> Result<(), VmError> {
        for region in regions {
            let next_slot = self
                .next_kvm_slot(1)
                .ok_or(VmError::NotEnoughMemorySlots(self.common.max_memslots))?;

            let arcd_region =
                Arc::new(GuestRegionMmapExt::dram_from_mmap_region(region, next_slot));

            self.register_memory_region(arcd_region)?
        }

        Ok(())
    }

    /// Register a new hotpluggable region to this [`Vm`].
    pub fn register_hotpluggable_memory_region(
        &mut self,
        region: GuestRegionMmap,
        slot_size: usize,
    ) -> Result<(), VmError> {
        // caller should ensure the slot size divides the region length.
        assert!(region.len().is_multiple_of(slot_size as u64));
        let slot_cnt = (region.len() / (slot_size as u64))
            .try_into()
            .map_err(|_| VmError::NotEnoughMemorySlots(self.common.max_memslots))?;
        let slot_from = self
            .next_kvm_slot(slot_cnt)
            .ok_or(VmError::NotEnoughMemorySlots(self.common.max_memslots))?;
        let arcd_region = Arc::new(GuestRegionMmapExt::hotpluggable_from_mmap_region(
            region, slot_from, slot_size,
        ));

        self.register_memory_region(arcd_region)
    }

    /// Register a list of new memory regions to this [`Vm`].
    ///
    /// Note: regions and state.regions need to be in the same order.
    pub fn restore_memory_regions(
        &mut self,
        regions: Vec<GuestRegionMmap>,
        state: &GuestMemoryState,
    ) -> Result<(), VmError> {
        for (region, state) in regions.into_iter().zip(state.regions.iter()) {
            let slot_cnt = state
                .plugged
                .len()
                .try_into()
                .map_err(|_| VmError::NotEnoughMemorySlots(self.common.max_memslots))?;

            let next_slot = self
                .next_kvm_slot(slot_cnt)
                .ok_or(VmError::NotEnoughMemorySlots(self.common.max_memslots))?;

            let arcd_region = Arc::new(GuestRegionMmapExt::from_state(region, state, next_slot)?);

            self.register_memory_region(arcd_region)?
        }

        Ok(())
    }

    /// Gets a reference to the kvm file descriptor owned by this VM.
    pub fn fd(&self) -> &VmFd {
        &self.common.fd
    }

    /// Gets a reference to this [`Vm`]'s [`GuestMemoryMmap`] object
    pub fn guest_memory(&self) -> &GuestMemoryMmap {
        &self.common.guest_memory
    }

    /// Gets a mutable reference to this [`Vm`]'s [`ResourceAllocator`] object
    pub fn resource_allocator(&self) -> MutexGuard<'_, ResourceAllocator> {
        self.common
            .resource_allocator
            .lock()
            .expect("Poisoned lock")
    }

    /// Resets the KVM dirty bitmap for each of the guest's memory regions.
    pub fn reset_dirty_bitmap(&self) {
        self.guest_memory()
            .iter()
            .flat_map(|region| region.plugged_slots())
            .for_each(|mem_slot| {
                let _ = self.fd().get_dirty_log(mem_slot.slot, mem_slot.slice.len());
            });
    }

    /// Retrieves the KVM dirty bitmap for each of the guest's memory regions.
    pub fn get_dirty_bitmap(&self, page_size: usize) -> Result<DirtyBitmap, VmError> {
        self.guest_memory()
            .iter()
            .flat_map(|region| region.plugged_slots())
            .map(|mem_slot| {
                let bitmap = match mem_slot.slice.bitmap() {
                    Some(_) => {
                        let words = self
                            .fd()
                            .get_dirty_log(mem_slot.slot, mem_slot.slice.len())
                            .map_err(VmError::GetDirtyLog)?;
                        // Preserve each destructive read immediately, even if
                        // a subsequent slot's ioctl fails.
                        use crate::vstate::memory::Bitmap;
                        for (i, word) in words.iter().enumerate() {
                            for bit in 0..64 {
                                if word & (1u64 << bit) != 0 {
                                    mem_slot.slice.bitmap().mark_dirty(
                                        (i * 64 + bit) * crate::arch::host_page_size(),
                                        1,
                                    );
                                }
                            }
                        }
                        words
                    }
                    None => mincore_bitmap(
                        mem_slot.slice.ptr_guard_mut().as_ptr(),
                        mem_slot.slice.len(),
                        page_size,
                    )?,
                };
                Ok((mem_slot.slot, bitmap))
            })
            .collect()
    }

    /// Preserve guest and device writes before clearing a checkpoint epoch.
    fn retain_direct_mem_dirty(&self) {
        let mut history = self.common.direct_mem_dirty.lock().expect("Poisoned lock");
        for slot in self.guest_memory().iter().flat_map(|r| r.plugged_slots()) {
            if slot.slice.bitmap().is_none() {
                continue;
            }
            let pages = slot.slice.len() / host_page_size();
            let words = history
                .entry(slot.slot)
                .or_insert_with(|| vec![0; pages.div_ceil(64)]);
            for page in 0..pages {
                if slot.slice.bitmap().dirty_at(page * host_page_size()) {
                    words[page / 64] |= 1u64 << (page % 64);
                }
            }
        }
    }

    /// Begin a new checkpoint epoch without losing changes to the original
    /// direct-mem template. Call only after all destructive KVM reads have
    /// been preserved in the userspace bitmap.
    pub(crate) fn reset_dirty_epoch(&self) {
        self.retain_direct_mem_dirty();
        self.guest_memory().reset_dirty();
    }

    /// Which guest pages of an anonymous or memfd-backed slot were ever installed, `None` for
    /// other memory.
    ///
    /// The page fault handler reads a memfd directly, which does not fault: a page that was
    /// never installed reads as zeros there. It still matches the loaded snapshot, whether or
    /// not it counts as dirty: network receive buffers are marked before anything is written.
    /// Without dirty tracking every page counts as dirty, so the never installed pages of
    /// anonymous memory would be loaded only to be exported again.
    ///
    /// A page that was discarded since (balloon, memory hotplug) is not installed either and reads
    /// as zeros. The page fault handler learns of it from UFFD_EVENT_REMOVE and has to export it.
    ///
    /// `pagemap` is opened by the first slot that needs it, for all slots of a query.
    fn installed_pages(
        &self,
        slot: &GuestMemorySlot<'_>,
        page_size: usize,
        pagemap: &mut Option<PagemapReader>,
    ) -> Result<Option<Vec<u64>>, VmError> {
        let Some(region) = self.guest_memory().find_region(slot.guest_addr) else {
            return Ok(None);
        };
        let file = region.file_offset();
        if file.is_some() && region.flags() & libc::MAP_SHARED == 0 {
            return Ok(None);
        }
        let len = slot.slice.len();
        let addr = slot.slice.ptr_guard_mut().as_ptr();
        // Huge pages are not swapped out, and hugetlbfs does not implement SEEK_DATA.
        if page_size != host_page_size() {
            return mincore_bitmap(addr, len, page_size).map(Some);
        }
        let Some(file) = file else {
            let reader = match pagemap {
                Some(reader) => reader,
                None => pagemap.insert(PagemapReader::new(page_size)?),
            };
            return Ok(Some(reader.populated_pages(addr as usize, len)?));
        };
        // Unlike mincore, SEEK_DATA also finds the pages that were swapped out.
        let base = file.start() + (slot.guest_addr.0 - region.start_addr().0);
        let end = base + len as u64;
        let seek = |offset: u64, whence| {
            // SAFETY: lseek has no memory safety requirements, and nothing uses the position.
            let r = unsafe { libc::lseek(file.file().as_raw_fd(), offset as i64, whence) };
            match errno::Error::last() {
                _ if r >= 0 => Ok((r as u64).min(end)),
                // There is no data up to the end of the file.
                err if err.errno() == libc::ENXIO => Ok(end),
                err => Err(VmError::SeekMemfd(err)),
            }
        };
        let mut bitmap = vec![0u64; (len / page_size).div_ceil(64)];
        let mut data = seek(base, libc::SEEK_DATA)?;
        while data < end {
            let hole = seek(data, libc::SEEK_HOLE)?;
            for page in (data - base) as usize / page_size..(hole - base) as usize / page_size {
                bitmap[page / 64] |= 1u64 << (page % 64);
            }
            data = seek(hole, libc::SEEK_DATA)?;
        }
        Ok(Some(bitmap))
    }

    /// Cumulative direct-mem export bitmap, at the configured guest page size.
    /// Reading KVM's log also preserves it in the checkpoint ledger; neither
    /// repeated queries nor checkpoint resets consume this bitmap.
    pub fn get_dirty_memory(&self, page_size: usize) -> Result<Vec<u64>, VmError> {
        let host_page = host_page_size();
        if page_size == 0 || !page_size.is_multiple_of(host_page) {
            return Err(MemoryError::Unaligned.into());
        }
        let slots: Vec<_> = self
            .guest_memory()
            .iter()
            .flat_map(|r| r.plugged_slots())
            .collect();
        if slots
            .iter()
            .any(|s| !s.slice.len().is_multiple_of(page_size))
        {
            return Err(MemoryError::Unaligned.into());
        }
        if self.dirty_tracking() != DirtyTrackingBackend::Off {
            self.get_dirty_bitmap(host_page)?;
        }
        self.retain_direct_mem_dirty();
        let history = self.common.direct_mem_dirty.lock().expect("Poisoned lock");
        let pages: usize = slots.iter().map(|s| s.slice.len() / page_size).sum();
        let mut bitmap = vec![0u64; pages.div_ceil(64)];
        let mut offset = 0;
        let mut pagemap = None;
        for slot in slots {
            let words = history.get(&slot.slot);
            let installed = self.installed_pages(&slot, page_size, &mut pagemap)?;
            for page in 0..slot.slice.len() / host_page {
                let guest_page = page / (page_size / host_page);
                if installed
                    .as_ref()
                    .is_some_and(|p| p[guest_page / 64] & (1u64 << (guest_page % 64)) == 0)
                {
                    continue;
                }
                // With no tracking, export every page instead of silently
                // omitting guest writes or relying on pagemap WP_ASYNC.
                if slot.slice.bitmap().is_none()
                    || words.is_some_and(|w| w[page / 64] & (1u64 << (page % 64)) != 0)
                {
                    let flat = offset + guest_page;
                    bitmap[flat / 64] |= 1u64 << (flat % 64);
                }
            }
            offset += slot.slice.len() / page_size;
        }
        Ok(bitmap)
    }

    /// Takes a snapshot of the virtual machine running inside the given [`Vmm`] and saves it to
    /// `mem_file_path`.
    ///
    /// If `snapshot_type` is [`SnapshotType::Diff`], and `mem_file_path` exists and is a snapshot
    /// file of matching size, then the diff snapshot will be directly merged into the existing
    /// snapshot. Otherwise, existing files are simply overwritten.
    pub(crate) fn snapshot_memory_to_file(
        &self,
        mem_file_path: &Path,
        snapshot_type: SnapshotType,
        _page_size: usize,
        dirty_bitmap_path: Option<&Path>,
    ) -> Result<(), CreateSnapshotError> {
        use self::CreateSnapshotError::*;

        // Need to check this here, as we create the file in the line below
        let file_existed = mem_file_path.exists();

        let mut file = OpenOptions::new()
            .write(true)
            .create(true)
            .truncate(false)
            .open(mem_file_path)
            .map_err(|err| MemoryBackingFile("open", err))?;

        // Determine what size our total memory area is.
        let mem_size_mib = mem_size_mib(self.guest_memory());
        let expected_size = mem_size_mib * 1024 * 1024;

        if file_existed {
            let file_size = file
                .metadata()
                .map_err(|e| MemoryBackingFile("get_metadata", e))?
                .len();

            // Here we only truncate the file if the size mismatches.
            // - For full snapshots, the entire file's contents will be overwritten anyway. We have
            //   to avoid truncating here to deal with the edge case where it represents the
            //   snapshot file from which this very microVM was loaded (as modifying the memory file
            //   would be reflected in the mmap of the file, meaning a truncate operation would zero
            //   out guest memory, and thus corrupt the VM).
            // - For diff snapshots, we want to merge the diff layer directly into the file.
            if file_size != expected_size {
                file.set_len(0)
                    .map_err(|err| MemoryBackingFile("truncate", err))?;
            }
        }

        // Set the length of the file to the full size of the memory area.
        file.set_len(expected_size)
            .map_err(|e| MemoryBackingFile("set_length", e))?;

        // KVM dirty logs and FCDB sidecars use host pages, including when
        // guest memory is backed by huge pages.
        let page_size = crate::arch::host_page_size();
        let total_pages = expected_size as usize / page_size;
        let written_bitmap = match snapshot_type {
            SnapshotType::Diff => {
                let dirty_bitmap = self.get_dirty_bitmap(page_size)?;
                self.guest_memory().dump_dirty(&mut file, &dirty_bitmap)?
            }
            SnapshotType::Full => {
                // Capture KVM writes into the ledger before doing file I/O.
                if self.dirty_tracking() != DirtyTrackingBackend::Off {
                    let bitmap = self.get_dirty_bitmap(page_size)?;
                    self.guest_memory().store_dirty_bitmap(&bitmap, page_size);
                }
                self.guest_memory().dump(&mut file)?;
                let mut words = vec![u64::MAX; total_pages.div_ceil(64)];
                if total_pages % 64 != 0 {
                    *words.last_mut().unwrap() = (1u64 << (total_pages % 64)) - 1;
                }
                words
            }
        };
        if let Some(path) = dirty_bitmap_path {
            let bytes = crate::vstate::memory::serialize_dirty_bitmap(
                &written_bitmap,
                page_size,
                total_pages,
            );
            let mut sidecar = OpenOptions::new()
                .write(true)
                .create(true)
                .truncate(true)
                .open(path)
                .map_err(|e| MemoryBackingFile("open_bitmap", e))?;
            sidecar
                .write_all(&bytes)
                .map_err(|e| MemoryBackingFile("write_bitmap", e))?;
            sidecar
                .sync_all()
                .map_err(|e| MemoryBackingFile("sync_bitmap", e))?;
        }
        file.flush().map_err(|e| MemoryBackingFile("flush", e))?;
        file.sync_all()
            .map_err(|e| MemoryBackingFile("sync_all", e))?;
        self.reset_dirty_epoch();
        Ok(())
    }

    /// Register a device IRQ
    pub fn register_irq(&self, fd: &EventFd, gsi: u32) -> Result<(), errno::Error> {
        self.common.fd.register_irqfd(fd, gsi)?;

        let mut entry = kvm_irq_routing_entry {
            gsi,
            type_: KVM_IRQ_ROUTING_IRQCHIP,
            ..Default::default()
        };
        #[cfg(target_arch = "x86_64")]
        {
            entry.u.irqchip.irqchip = KVM_IRQCHIP_IOAPIC;
        }
        #[cfg(target_arch = "aarch64")]
        {
            entry.u.irqchip.irqchip = 0;
        }
        entry.u.irqchip.pin = gsi;

        self.common
            .interrupts
            .lock()
            .expect("Poisoned lock")
            .insert(
                gsi,
                RoutingEntry {
                    entry,
                    masked: false,
                },
            );
        Ok(())
    }

    /// Register an MSI device interrupt
    pub fn register_msi(
        &self,
        route: &MsixVector,
        masked: bool,
        config: MsixVectorConfig,
    ) -> Result<(), errno::Error> {
        let mut entry = kvm_irq_routing_entry {
            gsi: route.gsi,
            type_: KVM_IRQ_ROUTING_MSI,
            ..Default::default()
        };
        entry.u.msi.address_lo = config.low_addr;
        entry.u.msi.address_hi = config.high_addr;
        entry.u.msi.data = config.data;

        if self.common.fd.check_extension(kvm_ioctls::Cap::MsiDevid) {
            // According to KVM documentation:
            // https://docs.kernel.org/virt/kvm/api.html#kvm-set-gsi-routing
            //
            // if the capability is set, we need to set the flag and provide a valid unique device
            // ID. "For PCI, this is usually a BDF identifier in the lower 16 bits".
            //
            // The layout of `config.devid` is:
            //
            // |---- 16 bits ----|-- 8 bits --|-- 5 bits --|-- 3 bits --|
            // |      segment    |     bus    |   device   |  function  |
            //
            // For the time being, we are using a single PCI segment and a single bus per segment
            // so just passing config.devid should be fine.
            entry.flags = KVM_MSI_VALID_DEVID;
            entry.u.msi.__bindgen_anon_1.devid = config.devid;
        }

        self.common
            .interrupts
            .lock()
            .expect("Poisoned lock")
            .insert(route.gsi, RoutingEntry { entry, masked });

        Ok(())
    }

    /// Create a group of MSI-X interrupts
    pub fn create_msix_group(vm: Arc<Vm>, count: u16) -> Result<MsixVectorGroup, InterruptError> {
        debug!("Creating new MSI group with {count} vectors");
        let mut vectors = Vec::with_capacity(count as usize);
        for gsi in vm
            .resource_allocator()
            .allocate_gsi_msi(count as u32)?
            .iter()
        {
            vectors.push(MsixVector::new(*gsi, false)?);
        }

        Ok(MsixVectorGroup { vm, vectors })
    }

    /// Set GSI routes to KVM
    pub fn set_gsi_routes(&self) -> Result<(), InterruptError> {
        let entries = self.common.interrupts.lock().expect("Poisoned lock");
        let mut routes = KvmIrqRouting::new(0)?;

        for entry in entries.values() {
            if entry.masked {
                continue;
            }
            routes.push(entry.entry)?;
        }

        self.common.fd.set_gsi_routing(&routes)?;
        Ok(())
    }
}

/// Use `mincore(2)` to overapproximate the dirty bitmap for the given memslot. To be used
/// if a diff snapshot is requested, but dirty page tracking wasn't enabled.
pub(crate) fn mincore_bitmap(
    addr: *mut u8,
    len: usize,
    page_size: usize,
) -> Result<Vec<u64>, VmError> {
    // TODO: Once Host 5.10 goes out of support, we can make this more robust and work on
    // swap-enabled systems, by doing mlock2(MLOCK_ONFAULT)/munlock() in this function (to
    // force swapped-out pages to get paged in, so that mincore will consider them incore).
    // However, on AMD (m6a/m7a) 5.10, doing so introduces a 100%/30ms regression to snapshot
    // creation, even if swap is disabled, so currently it cannot be done.

    // Mincore always works at PAGE_SIZE granularity, even if the VMA we are dealing with
    // is a hugetlbfs VMA (e.g. to report a single hugepage as "present", mincore will
    // give us 512 4k markers with the lowest bit set).
    let host_page_size = host_page_size();
    let mut mincore_bitmap = vec![0u8; len / host_page_size];
    // The bitmap we return though tracks pages in terms of the actually used page size: a page
    // is present if any of its host pages is. In a hugetlbfs VMA either all of them are or none.
    let mut bitmap = vec![0u64; (len / page_size).div_ceil(64)];

    // SAFETY: The safety invariants of GuestRegionMmap ensure that region.as_ptr() is a valid
    // userspace mapping of size region.len() bytes. The bitmap has exactly one byte for each
    // page in this userspace mapping. Note that mincore does not operate on bitmaps like
    // KVM_MEM_LOG_DIRTY_PAGES, but rather it uses 8 bits per page (e.g. 1 byte), setting the
    // least significant bit to 1 if the page corresponding to a byte is in core (available in
    // the page cache and resolvable via just a minor page fault).
    let r = unsafe { libc::mincore(addr.cast(), len, mincore_bitmap.as_mut_ptr()) };

    if r != 0 {
        return Err(VmError::Mincore(vmm_sys_util::errno::Error::last()));
    }

    let step = page_size / host_page_size;
    for (page_idx, pages) in mincore_bitmap.chunks(step).enumerate() {
        let present = pages.iter().any(|b| b & 0x1 != 0);
        bitmap[page_idx / 64] |= u64::from(present) << (page_idx as u64 % 64);
    }

    Ok(bitmap)
}

impl DeviceRelocation for Vm {
    fn move_bar(
        &self,
        _old_base: u64,
        _new_base: u64,
        _len: u64,
        _pci_dev: &mut dyn PciDevice,
    ) -> Result<(), DeviceRelocationError> {
        Err(DeviceRelocationError::NotSupported)
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use std::sync::atomic::Ordering;

    use vm_memory::GuestAddress;
    use vm_memory::mmap::MmapRegionBuilder;

    use super::*;
    use crate::snapshot::Persist;
    #[cfg(target_arch = "x86_64")]
    use crate::snapshot::Snapshot;
    use crate::test_utils::single_region_mem_raw;
    use crate::utils::mib_to_bytes;
    use crate::vstate::kvm::Kvm;
    use crate::vstate::memory::GuestRegionMmap;

    // Auxiliary function being used throughout the tests.
    pub(crate) fn setup_vm() -> (Kvm, Vm) {
        let kvm = Kvm::new(vec![]).expect("Cannot create Kvm");
        let vm = Vm::new(&kvm).expect("Cannot create new vm");
        (kvm, vm)
    }

    // Auxiliary function being used throughout the tests.
    pub(crate) fn setup_vm_with_memory(mem_size: usize) -> (Kvm, Vm) {
        let (kvm, mut vm) = setup_vm();
        let gm = single_region_mem_raw(mem_size);
        vm.register_dram_memory_regions(gm).unwrap();
        (kvm, vm)
    }

    #[test]
    fn test_direct_mem_dirty_survives_checkpoint_epochs() {
        use crate::vmm_config::machine_config::HugePageConfig;
        use crate::vstate::memory::{Bytes, anonymous};
        use vmm_sys_util::tempfile::TempFile;

        let (_, mut vm) = setup_vm();
        let huge_page = 2 * 1024 * 1024;
        let host_page = host_page_size();
        vm.register_dram_memory_regions(
            anonymous(
                [
                    (GuestAddress(0), huge_page),
                    (GuestAddress(0x400000), huge_page),
                ]
                .into_iter(),
                true,
                HugePageConfig::None,
            )
            .unwrap(),
        )
        .unwrap();
        vm.setup_dirty_tracking().unwrap();
        let mem = vm.guest_memory();
        // Only the last host page of the first hugepage is dirty. Sampling
        // the first host page would lose this write.
        mem.write(&[42], GuestAddress((huge_page - host_page) as u64))
            .unwrap();
        assert_eq!(vm.get_dirty_memory(huge_page).unwrap(), vec![1]);
        assert_eq!(vm.get_dirty_memory(huge_page).unwrap(), vec![1]);

        let file = TempFile::new().unwrap();
        let sidecar = TempFile::new().unwrap();
        vm.snapshot_memory_to_file(
            file.as_path(),
            SnapshotType::Diff,
            host_page,
            Some(sidecar.as_path()),
        )
        .unwrap();
        let (_, _, written) = crate::vstate::memory::deserialize_dirty_bitmap(
            &std::fs::read(sidecar.as_path()).unwrap(),
        )
        .unwrap();
        let last = huge_page / host_page - 1;
        // GET must not consume the checkpoint's epoch.
        assert_eq!(written[last / 64], 1u64 << (last % 64));
        assert!(
            !mem.iter()
                .next()
                .unwrap()
                .bitmap()
                .dirty_at(huge_page - host_page)
        );
        assert_eq!(vm.get_dirty_memory(huge_page).unwrap(), vec![1]);

        mem.write(&[43], GuestAddress(0x400000 + host_page as u64))
            .unwrap();
        // The second slot starts at bit 1, with no u64 padding or GPA gap.
        assert_eq!(vm.get_dirty_memory(huge_page).unwrap(), vec![3]);
        vm.snapshot_memory_to_file(file.as_path(), SnapshotType::Full, host_page, None)
            .unwrap();
        assert_eq!(vm.get_dirty_memory(huge_page).unwrap(), vec![3]);
        let words = vm.get_dirty_memory(host_page).unwrap();
        assert_eq!(words.iter().map(|w| w.count_ones()).sum::<u32>(), 2);
        assert!(vm.get_dirty_memory(0).is_err());
        assert!(vm.get_dirty_memory(host_page + 1).is_err());
    }

    #[test]
    fn test_direct_mem_dirty_without_tracking() {
        use crate::vmm_config::machine_config::HugePageConfig;
        use crate::vstate::memory::{Bytes, GuestMemory, anonymous};

        let (_, mut vm) = setup_vm();
        let page = host_page_size();
        vm.register_dram_memory_regions(
            anonymous(
                [
                    (GuestAddress(0), 63 * page),
                    (GuestAddress(0x100000), 2 * page),
                ]
                .into_iter(),
                false,
                HugePageConfig::None,
            )
            .unwrap(),
        )
        .unwrap();
        // No KVM dirty log is enabled. Include every page that was installed, pack across
        // slot boundaries and keep unused tail bits zero.
        assert_eq!(vm.get_dirty_memory(page).unwrap(), vec![0, 0]);
        let mem = vm.guest_memory();
        for addr in [page, 62 * page, 0x100000 + page] {
            mem.write(&[42], GuestAddress(addr as u64)).unwrap();
        }
        assert_eq!(
            vm.get_dirty_memory(page).unwrap(),
            vec![1 << 1 | 1 << 62, 1]
        );
        // A discarded page is gone, one that was only read is installed.
        let host = |addr| mem.get_host_address(GuestAddress(addr)).unwrap();
        // SAFETY: the address belongs to a mapping of the guest memory.
        let r = unsafe { libc::madvise(host(page as u64).cast(), page, libc::MADV_DONTNEED) };
        assert_eq!(r, 0);
        mem.read(&mut [0], GuestAddress(5 * page as u64)).unwrap();
        assert_eq!(
            vm.get_dirty_memory(page).unwrap(),
            vec![1 << 5 | 1 << 62, 1]
        );
        for addr in (0..63 * page).step_by(page).chain([0x100000]) {
            mem.write(&[42], GuestAddress(addr as u64)).unwrap();
        }
        assert_eq!(vm.get_dirty_memory(page).unwrap(), vec![u64::MAX, 1]);
    }

    #[test]
    fn test_direct_mem_dirty_memfd() {
        use crate::vmm_config::machine_config::HugePageConfig;
        use crate::vstate::memory::{Bytes, GuestMemoryExtension, memfd_backed};

        let page = host_page_size();
        for track in [false, true] {
            let (_, mut vm) = setup_vm();
            let (regions, _memfd) = memfd_backed(
                &[
                    (GuestAddress(0), 63 * page),
                    (GuestAddress(0x100000), 2 * page),
                ],
                track,
                HugePageConfig::None,
            )
            .unwrap();
            vm.register_dram_memory_regions(regions).unwrap();
            // Holes of the memfd read as zeros and must not be exported, not even
            // when a device has marked them ahead of a write.
            let mem = vm.guest_memory();
            mem.mark_dirty(GuestAddress(0), 63 * page);
            assert_eq!(vm.get_dirty_memory(page).unwrap(), vec![0, 0]);
            for addr in [page, 3 * page, 62 * page, 0x100000 + page] {
                mem.write(&[42], GuestAddress(addr as u64)).unwrap();
            }
            let dirty = vm.get_dirty_memory(page).unwrap();
            assert_eq!(dirty, vec![1 << 1 | 1 << 3 | 1 << 62, 1]);
        }
    }

    #[test]
    fn test_checkpoint_sidecar_failure_keeps_dirty_epoch() {
        use crate::vmm_config::machine_config::HugePageConfig;
        use crate::vstate::memory::{Bitmap, Bytes, GuestAddress, anonymous};
        use vmm_sys_util::tempdir::TempDir;
        use vmm_sys_util::tempfile::TempFile;
        let (_, mut vm) = setup_vm();
        vm.register_dram_memory_regions(
            anonymous(
                [(GuestAddress(0), 1024 * 1024)].into_iter(),
                true,
                HugePageConfig::None,
            )
            .unwrap(),
        )
        .unwrap();
        vm.setup_dirty_tracking().unwrap();
        let mem = vm.guest_memory();
        mem.write(&[42], GuestAddress(4096)).unwrap();
        let output = TempFile::new().unwrap();
        let dir = TempDir::new().unwrap();
        let bad = dir.as_path().join("missing/bitmap");
        assert!(
            vm.snapshot_memory_to_file(output.as_path(), SnapshotType::Diff, 4096, Some(&bad))
                .is_err()
        );
        assert!(mem.iter().next().unwrap().bitmap().dirty_at(4096));
        let bitmap = TempFile::new().unwrap();
        vm.snapshot_memory_to_file(
            output.as_path(),
            SnapshotType::Diff,
            4096,
            Some(bitmap.as_path()),
        )
        .unwrap();
        let (_, _, words) = crate::vstate::memory::deserialize_dirty_bitmap(
            &std::fs::read(bitmap.as_path()).unwrap(),
        )
        .unwrap();
        assert_eq!(words[0], 2);
        assert!(!mem.iter().next().unwrap().bitmap().dirty_at(4096));
    }

    #[test]
    fn test_new() {
        // Testing with a valid /dev/kvm descriptor.
        let kvm = Kvm::new(vec![]).expect("Cannot create Kvm");
        Vm::new(&kvm).unwrap();
    }

    #[test]
    fn test_register_memory_regions() {
        let (_, mut vm) = setup_vm();

        // Trying to set a memory region with a size that is not a multiple of GUEST_PAGE_SIZE
        // will result in error.
        let gm = single_region_mem_raw(0x10);
        let res = vm.register_dram_memory_regions(gm);
        assert_eq!(
            res.unwrap_err().to_string(),
            "Cannot set the memory regions: Invalid argument (os error 22)"
        );

        let gm = single_region_mem_raw(0x1000);
        let res = vm.register_dram_memory_regions(gm);
        res.unwrap();
    }

    #[test]
    fn test_too_many_regions() {
        let (kvm, mut vm) = setup_vm();
        let max_nr_regions = kvm.max_nr_memslots();

        // SAFETY: valid mmap parameters
        let ptr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                0x1000,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_ANONYMOUS | libc::MAP_PRIVATE,
                -1,
                0,
            )
        };

        assert_ne!(ptr, libc::MAP_FAILED);

        for i in 0..=max_nr_regions {
            // SAFETY: we assert above that the ptr is valid, and the size matches what we passed to
            // mmap
            let region = unsafe {
                MmapRegionBuilder::new(0x1000)
                    .with_raw_mmap_pointer(ptr.cast())
                    .build()
                    .unwrap()
            };

            let region = GuestRegionMmap::new(region, GuestAddress(i as u64 * 0x1000)).unwrap();

            let res = vm.register_dram_memory_regions(vec![region]);

            if max_nr_regions <= i {
                assert!(
                    matches!(res, Err(VmError::NotEnoughMemorySlots(v)) if v == max_nr_regions),
                    "{:?} at iteration {}",
                    res,
                    i
                );
            } else {
                res.unwrap_or_else(|_| {
                    panic!(
                        "to be able to insert more regions in iteration {i} - max_nr_memslots: \
                         {max_nr_regions} - num_regions: {}",
                        vm.guest_memory().num_regions()
                    )
                });
            }
        }
    }

    #[test]
    fn test_create_vcpus() {
        let vcpu_count = 2;
        let (_, mut vm) = setup_vm_with_memory(mib_to_bytes(128));

        let (vcpu_vec, _) = vm.create_vcpus(vcpu_count).unwrap();

        assert_eq!(vcpu_vec.len(), vcpu_count as usize);
    }

    fn enable_irqchip(vm: &mut Vm) {
        #[cfg(target_arch = "x86_64")]
        vm.setup_irqchip().unwrap();
        #[cfg(target_arch = "aarch64")]
        vm.setup_irqchip(1).unwrap();
    }

    fn create_msix_group(vm: &Arc<Vm>) -> MsixVectorGroup {
        Vm::create_msix_group(vm.clone(), 4).unwrap()
    }

    #[test]
    fn test_msi_vector_group_new() {
        let (_, vm) = setup_vm_with_memory(mib_to_bytes(128));
        let vm = Arc::new(vm);
        let msix_group = create_msix_group(&vm);
        assert_eq!(msix_group.num_vectors(), 4);
    }

    #[test]
    fn test_msi_vector_group_enable_disable() {
        let (_, mut vm) = setup_vm_with_memory(mib_to_bytes(128));
        enable_irqchip(&mut vm);
        let vm = Arc::new(vm);
        let msix_group = create_msix_group(&vm);

        // Initially all vectors are disabled
        for route in &msix_group.vectors {
            assert!(!route.enabled.load(Ordering::Acquire))
        }

        // Enable works
        msix_group.enable().unwrap();
        for route in &msix_group.vectors {
            assert!(route.enabled.load(Ordering::Acquire));
        }
        // Enabling an enabled group doesn't error out
        msix_group.enable().unwrap();

        // Disable works
        msix_group.disable().unwrap();
        for route in &msix_group.vectors {
            assert!(!route.enabled.load(Ordering::Acquire))
        }
        // Disabling a disabled group doesn't error out
    }

    #[test]
    fn test_msi_vector_group_trigger() {
        let (_, mut vm) = setup_vm_with_memory(mib_to_bytes(128));
        enable_irqchip(&mut vm);

        let vm = Arc::new(vm);
        let msix_group = create_msix_group(&vm);

        // We can now trigger all vectors
        for i in 0..4 {
            msix_group.trigger(i).unwrap()
        }

        // We can't trigger an invalid vector
        msix_group.trigger(4).unwrap_err();
    }

    #[test]
    fn test_msi_vector_group_notifier() {
        let (_, vm) = setup_vm_with_memory(mib_to_bytes(128));
        let vm = Arc::new(vm);
        let msix_group = create_msix_group(&vm);

        for i in 0..4 {
            assert!(msix_group.notifier(i).is_some());
        }

        assert!(msix_group.notifier(4).is_none());
    }

    #[test]
    fn test_msi_vector_group_update_invalid_vector() {
        let (_, mut vm) = setup_vm_with_memory(mib_to_bytes(128));
        enable_irqchip(&mut vm);
        let vm = Arc::new(vm);
        let msix_group = create_msix_group(&vm);
        let config = MsixVectorConfig {
            high_addr: 0x42,
            low_addr: 0x12,
            data: 0x12,
            devid: 0xafa,
        };
        msix_group.update(0, config, true, true).unwrap();
        msix_group.update(4, config, true, true).unwrap_err();
    }

    #[test]
    fn test_msi_vector_group_update() {
        let (_, mut vm) = setup_vm_with_memory(mib_to_bytes(128));
        enable_irqchip(&mut vm);
        let vm = Arc::new(vm);
        assert!(vm.common.interrupts.lock().unwrap().is_empty());
        let msix_group = create_msix_group(&vm);

        // Set some configuration for the vectors. Initially all are masked
        let mut config = MsixVectorConfig {
            high_addr: 0x42,
            low_addr: 0x13,
            data: 0x12,
            devid: 0xafa,
        };
        for i in 0..4 {
            config.data = 0x12 * i;
            msix_group.update(i as usize, config, true, false).unwrap();
        }

        // All vectors should be disabled
        for vector in &msix_group.vectors {
            assert!(!vector.enabled.load(Ordering::Acquire));
        }

        for i in 0..4 {
            let gsi = crate::arch::GSI_MSI_START + i;
            let interrupts = vm.common.interrupts.lock().unwrap();
            let kvm_route = interrupts.get(&gsi).unwrap();
            assert!(kvm_route.masked);
            assert_eq!(kvm_route.entry.gsi, gsi);
            assert_eq!(kvm_route.entry.type_, KVM_IRQ_ROUTING_MSI);
            // SAFETY: because we know we setup MSI routes.
            unsafe {
                assert_eq!(kvm_route.entry.u.msi.address_hi, 0x42);
                assert_eq!(kvm_route.entry.u.msi.address_lo, 0x13);
                assert_eq!(kvm_route.entry.u.msi.data, 0x12 * i);
            }
        }

        // Simply enabling the vectors should not update the registered IRQ routes
        msix_group.enable().unwrap();
        for i in 0..4 {
            let gsi = crate::arch::GSI_MSI_START + i;
            let interrupts = vm.common.interrupts.lock().unwrap();
            let kvm_route = interrupts.get(&gsi).unwrap();
            assert!(kvm_route.masked);
            assert_eq!(kvm_route.entry.gsi, gsi);
            assert_eq!(kvm_route.entry.type_, KVM_IRQ_ROUTING_MSI);
            // SAFETY: because we know we setup MSI routes.
            unsafe {
                assert_eq!(kvm_route.entry.u.msi.address_hi, 0x42);
                assert_eq!(kvm_route.entry.u.msi.address_lo, 0x13);
                assert_eq!(kvm_route.entry.u.msi.data, 0x12 * i);
            }
        }

        // Updating the config of a vector should enable its route (and only its route)
        config.data = 0;
        msix_group.update(0, config, false, true).unwrap();
        for i in 0..4 {
            let gsi = crate::arch::GSI_MSI_START + i;
            let interrupts = vm.common.interrupts.lock().unwrap();
            let kvm_route = interrupts.get(&gsi).unwrap();
            assert_eq!(kvm_route.masked, i != 0);
            assert_eq!(kvm_route.entry.gsi, gsi);
            assert_eq!(kvm_route.entry.type_, KVM_IRQ_ROUTING_MSI);
            // SAFETY: because we know we setup MSI routes.
            unsafe {
                assert_eq!(kvm_route.entry.u.msi.address_hi, 0x42);
                assert_eq!(kvm_route.entry.u.msi.address_lo, 0x13);
                assert_eq!(kvm_route.entry.u.msi.data, 0x12 * i);
            }
        }
    }

    #[test]
    fn test_msi_vector_group_persistence() {
        let (_, mut vm) = setup_vm_with_memory(mib_to_bytes(128));
        enable_irqchip(&mut vm);
        let vm = Arc::new(vm);
        let msix_group = create_msix_group(&vm);

        msix_group.enable().unwrap();
        let state = msix_group.save();
        let restored_group = MsixVectorGroup::restore(vm, &state).unwrap();

        assert_eq!(msix_group.num_vectors(), restored_group.num_vectors());
        // Even if an MSI group is enabled, we don't save it as such. During restoration, the PCI
        // transport will make sure the correct config is set for the vectors and enable them
        // accordingly.
        for (id, vector) in msix_group.vectors.iter().enumerate() {
            let new_vector = &restored_group.vectors[id];
            assert_eq!(vector.gsi, new_vector.gsi);
            assert!(!new_vector.enabled.load(Ordering::Acquire));
        }
    }

    #[cfg(target_arch = "x86_64")]
    #[test]
    fn test_restore_state_resource_allocator() {
        use vm_allocator::AllocPolicy;

        let mut snapshot_data = vec![0u8; 10000];
        let (_, mut vm) = setup_vm_with_memory(0x1000);
        vm.setup_irqchip().unwrap();

        // Allocate a GSI and some memory and make sure they are still allocated after restore
        let (gsi, range) = {
            let mut resource_allocator = vm.resource_allocator();

            let gsi = resource_allocator.allocate_gsi_msi(1).unwrap()[0];
            let range = resource_allocator
                .allocate_32bit_mmio_memory(1024, 1024, AllocPolicy::FirstMatch)
                .unwrap();
            (gsi, range)
        };

        let state = vm.save_state().unwrap();
        Snapshot::new(state)
            .save(&mut snapshot_data.as_mut_slice())
            .unwrap();

        let restored_state: VmState = Snapshot::load_without_crc_check(snapshot_data.as_slice())
            .unwrap()
            .data;
        vm.restore_state(&restored_state, false).unwrap();

        let mut resource_allocator = vm.resource_allocator();
        let gsi_new = resource_allocator.allocate_gsi_msi(1).unwrap()[0];
        assert_eq!(gsi + 1, gsi_new);

        resource_allocator
            .allocate_32bit_mmio_memory(1024, 1024, AllocPolicy::ExactMatch(range))
            .unwrap_err();
        let range_new = resource_allocator
            .allocate_32bit_mmio_memory(1024, 1024, AllocPolicy::FirstMatch)
            .unwrap();
        assert_eq!(range + 1024, range_new);
    }
}
