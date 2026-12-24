// Copyright 2026. SPDX-License-Identifier: Apache-2.0

//! In-place snapshot rollback: rewinds a paused, running microVM to a
//! previously taken snapshot without replacing the Firecracker process.
//!
//! The point is the cost function. Loading a snapshot into a fresh process
//! pays for process/KVM/vCPU/GIC/device construction and then faults the
//! whole working set back in — a price proportional to VM size. Rolling back
//! in place keeps every host resource (fds, eventfds, irqfd/ioeventfd
//! registrations, tap, memory mappings) and only writes back what diverged:
//! dirty pages, vCPU state, and device logical state. The price is
//! proportional to the pages dirtied since the target snapshot.
//!
//! The rollback runs on the VMM thread while the VM is paused, so the world
//! is frozen: no vCPU executes, no device event fires, nothing observes the
//! intermediate state.
//!
//! Failure model: everything before the memory write-back is validation and
//! bookkeeping with no side effects on guest state — an error leaves the VM
//! paused and resumable. From the memory write-back onwards the VM is a mix
//! of two moments in time until the sequence completes, so any error there
//! marks the VM `Faulted`: resume and snapshot operations are refused and the
//! orchestrator is expected to replace the process (its kill-and-rebuild
//! fallback path).

use std::fs::File;
use std::io::Read;
use std::os::unix::io::AsRawFd;
use std::time::Instant;

use crate::devices::virtio::device::VirtioDevice;
use crate::devices::virtio::generated::virtio_ids::{
    VIRTIO_ID_BALLOON as TYPE_BALLOON, VIRTIO_ID_BLOCK as TYPE_BLOCK, VIRTIO_ID_NET as TYPE_NET,
    VIRTIO_ID_RNG as TYPE_RNG, VIRTIO_ID_VSOCK as TYPE_VSOCK,
};
use crate::devices::virtio::persist::MmioTransportState;
use crate::logger::info;
use crate::persist::snapshot_state_from_file;
use crate::utils::{get_page_size, u64_to_usize};
use crate::vmm_config::instance_info::VmState;
use crate::vmm_config::snapshot::{RollbackResponse, RollbackSnapshotParams, RollbackTimings};
use crate::vstate::memory::{
    Bitmap, GuestMemory, GuestMemoryExtension, GuestMemoryMmap, GuestMemoryRegion,
    deserialize_dirty_bitmap, serialize_dirty_bitmap,
};
use crate::{DirtyBitmap, MicrovmState, Vmm};

/// Errors of an in-place rollback. Split by whether the VM survives them.
#[derive(Debug, thiserror::Error, displaydoc::Display)]
pub enum RollbackError {
    /// Rollback requires the microVM to be paused
    NotPaused,
    /// The microVM is faulted from an earlier failed rollback
    Faulted,
    /// Cannot load the snapshot file: {0}
    SnapshotFile(String),
    /// Snapshot does not match the running microVM: {0}
    Validation(String),
    /// Cannot read the revert bitmap: {0}
    RevertBitmap(String),
    /// Cannot open the memory file: {0}
    MemoryFile(String),
    /// Cannot read the live dirty bitmap: {0}
    DirtyBitmap(String),
    /// Cannot write the dirty bitmap file: {0}
    BitmapWrite(String),
    /// Reverting guest memory failed: {0}
    Memory(String),
    /// Restoring vCPU state failed: {0}
    Vcpu(String),
    /// Restoring interrupt controller state failed: {0}
    Gic(String),
    /// Restoring device state failed: {0}
    Devices(String),
}

impl RollbackError {
    /// Whether the failure happened past the commit point, leaving guest
    /// state torn between two moments in time.
    pub fn faults_vm(&self) -> bool {
        match self {
            RollbackError::NotPaused
            | RollbackError::Faulted
            | RollbackError::SnapshotFile(_)
            | RollbackError::Validation(_)
            | RollbackError::RevertBitmap(_)
            | RollbackError::MemoryFile(_)
            | RollbackError::DirtyBitmap(_)
            | RollbackError::BitmapWrite(_) => false,
            RollbackError::Memory(_)
            | RollbackError::Vcpu(_)
            | RollbackError::Gic(_)
            | RollbackError::Devices(_) => true,
        }
    }
}

fn micros(from: Instant) -> u64 {
    u64::try_from(from.elapsed().as_micros()).unwrap_or(u64::MAX)
}

/// Rolls the paused microVM back to the given snapshot in place.
///
/// On success the VM is left paused (the caller resumes it if asked to); the
/// dirty-page baseline is reset so the next Diff snapshot is relative to
/// exactly the restored state.
///
/// `track_dirty_pages` must mirror the machine config: with dirty tracking
/// off there is no KVM dirty log to read, and the revert set is whatever the
/// caller's bitmap says (the orchestrator passes an all-ones set then).
pub fn rollback_snapshot(
    vmm: &mut Vmm,
    params: &RollbackSnapshotParams,
    track_dirty_pages: bool,
) -> Result<RollbackResponse, RollbackError> {
    let start = Instant::now();
    let mut timings = RollbackTimings::default();

    // ── Phase 1: validation. No side effects on guest state. ──
    match vmm.instance_info.state {
        VmState::Paused => {}
        VmState::Faulted => return Err(RollbackError::Faulted),
        _ => return Err(RollbackError::NotPaused),
    }

    let state = snapshot_state_from_file(&params.snapshot_path)
        .map_err(|err| RollbackError::SnapshotFile(err.to_string()))?;

    let page_size =
        get_page_size().map_err(|err| RollbackError::Validation(format!("page size: {err}")))?;
    let mem_size: u64 = vmm.vm.guest_memory().iter().map(|r| r.len()).sum();
    let total_pages = u64_to_usize(mem_size) / page_size;

    validate_topology(vmm, &state, mem_size)?;

    // None = direct-write mode: the orchestrator already wrote the revert set
    // straight into this process's guest memory through the /memory/mappings
    // layout. Every later phase — baseline bookkeeping, translation
    // invalidation, vCPU/GIC/device restore — runs exactly the same; only
    // the memory write-back is elided.
    let mut mem_file = match &params.mem_file_path {
        Some(path) => {
            let file = File::open(path)
                .map_err(|err| RollbackError::MemoryFile(err.to_string()))?;
            let file_len = file
                .metadata()
                .map_err(|err| RollbackError::MemoryFile(err.to_string()))?
                .len();
            if file_len != mem_size {
                return Err(RollbackError::Validation(format!(
                    "memory file is {file_len} bytes, guest memory is {mem_size}"
                )));
            }

            Some(file)
        }
        None => None,
    };

    let file_bitmap = match &params.revert_bitmap_path {
        None => None,
        Some(path) => {
            let mut data = Vec::new();
            File::open(path)
                .and_then(|mut f| f.read_to_end(&mut data))
                .map_err(|err| RollbackError::RevertBitmap(err.to_string()))?;
            let (bm_page_size, bm_pages, words) = deserialize_dirty_bitmap(&data)
                .map_err(|err| RollbackError::RevertBitmap(err.to_string()))?;
            if bm_page_size != page_size || bm_pages != total_pages {
                return Err(RollbackError::RevertBitmap(format!(
                    "bitmap describes {bm_pages} pages of {bm_page_size} bytes, guest has \
                     {total_pages} pages of {page_size}"
                )));
            }
            Some(words)
        }
    };
    timings.validate = micros(start);

    // ── Phase 2: quiesce in-flight device I/O. ──
    let phase = Instant::now();
    quiesce_devices(vmm)?;
    timings.quiesce = micros(phase);

    // ── Phase 3: take the live dirty bitmap. KVM's read is destructive, so
    // the result is folded into the userspace bitmap first: whatever happens
    // next, the information "these pages diverged" is never lost. Skipped
    // when dirty tracking is off: no KVM dirty log was ever enabled, and the
    // caller's revert bitmap already covers the whole guest. ──
    let phase = Instant::now();
    let kvm_bitmap = if track_dirty_pages {
        let bitmap: DirtyBitmap = vmm
            .vm
            .get_dirty_bitmap(vmm.page_size)
            .map_err(|err| RollbackError::DirtyBitmap(err.to_string()))?;
        Some(bitmap)
    } else {
        None
    };
    if let Some(bitmap) = &kvm_bitmap {
        vmm.vm.guest_memory().store_dirty_bitmap(bitmap, page_size);
    }

    // revert set = live dirty pages ∪ caller-provided cumulative set.
    let mut revert = userspace_bitmap_flat(vmm.vm.guest_memory(), page_size, total_pages);
    if let Some(words) = &file_bitmap {
        for (dst, src) in revert.iter_mut().zip(words.iter()) {
            *dst |= *src;
        }
    }

    if !track_dirty_pages {
        revert.fill(u64::MAX);
        if total_pages % 64 != 0 {
            *revert.last_mut().unwrap() = (1u64 << (total_pages % 64)) - 1;
        }
    }

    // ────────── commit point ──────────
    // Guest memory changes from here on. Any failure now leaves a VM that is
    // partly at the target snapshot and partly at the present: Faulted.

    // ── Phase 4: revert memory. Skipped in direct-write mode: host-side
    // writes are invisible to KVM's dirty log exactly like restore_dirty's
    // own writes are, so the baseline fold in Phase 3 is all the bookkeeping
    // either way. ──
    let (restored_pages, restored_bytes) = match mem_file.as_mut() {
        Some(file) => vmm
            .vm
            .guest_memory()
            .restore_dirty(file, &revert, page_size)
            .map_err(|err| RollbackError::Memory(err.to_string()))?,
        None => (0, 0),
    };

    // The TLB invalidation only flips host VMA permissions: it shares no
    // state with the vCPU restore below and no vCPU runs
    // meanwhile. Run it on a helper thread so its cost overlaps with them
    // instead of adding to the serial path. The regions travel as raw
    // (address, length) pairs so the thread holds no borrow of the VMM;
    // the mappings cannot go away under it because rollback owns the Vmm
    // for the whole call. If the thread cannot be spawned, pay the cost
    // inline exactly like before.
    #[cfg(target_arch = "aarch64")]
    enum BgInvalidate {
        Running(std::thread::JoinHandle<Result<(), RollbackError>>),
        Finished(Result<(), RollbackError>),
    }
    #[cfg(target_arch = "aarch64")]
    let invalidate = {
        let regions: Vec<(usize, usize)> = vmm
            .vm
            .guest_memory()
            .iter()
            .map(|region| (region.as_ptr() as usize, region.len() as usize))
            .collect();
        match std::thread::Builder::new()
            .name("rollback-tlb-invalidate".to_string())
            .spawn({
                let regions = regions.clone();
                move || invalidate_guest_translations(&regions)
            }) {
            Ok(handle) => BgInvalidate::Running(handle),
            Err(_) => BgInvalidate::Finished(invalidate_guest_translations(&regions)),
        }
    };
    timings.memory = micros(phase);

    // ── Phase 5: vCPUs, in their own threads like every state operation. ──
    let phase = Instant::now();
    let mut state = state;
    let vcpu_states = std::mem::take(&mut state.vcpu_states);
    #[cfg(target_arch = "aarch64")]
    let mpidrs = crate::construct_kvm_mpidrs(&vcpu_states);
    // vCPU route is fixed to reinit (the KVM-defined reset + full restore):
    // it won the G1 gate (p95 48.3ms vs 145.3ms) and the registers-only
    // route was removed with the measurement.
    vmm.restore_vcpu_states_in_place(vcpu_states)
        .map_err(|err| RollbackError::Vcpu(format!("{err:?}")))?;
    timings.vcpus = micros(phase);

    // ── Phase 6: interrupt controller, against the existing device fd. ──
    let phase = Instant::now();
    // Restoring ITS tables reads guest RAM through KVM. Finish the helper's
    // temporary PROT_NONE pass before those reads, not just before rebuilding
    // the virtqueues. Otherwise table restoration can fail with EFAULT.
    #[cfg(target_arch = "aarch64")]
    match invalidate {
        BgInvalidate::Running(handle) => handle.join().unwrap_or_else(|_| {
            Err(RollbackError::Memory(
                "TLB invalidation thread panicked".to_string(),
            ))
        }),
        BgInvalidate::Finished(result) => result,
    }?;
    #[cfg(target_arch = "aarch64")]
    vmm.vm
        .get_irqchip()
        .restore_device_in_place(&mpidrs, &state.vm_state.gic)
        .map_err(|err| RollbackError::Gic(err.to_string()))?;
    #[cfg(target_arch = "x86_64")]
    vmm.vm
        .restore_state_in_place(&state.vm_state)
        .map_err(|err| RollbackError::Gic(err.to_string()))?;
    timings.gic = micros(phase);

    // ── Phase 7: device logical state, written onto the live objects. ──
    let phase = Instant::now();

    // Serial console internal state is not part of snapshots; re-init it the
    // same way the ordinary restore path does.
    vmm.device_manager
        .emulate_serial_init()
        .map_err(|err| RollbackError::Devices(format!("serial init: {err}")))?;

    // Clear writes made while restoring the baseline; the generation ID and
    // queue pages are recorded as changes relative to the target file after
    // the queue rebuild below.
    vmm.vm.reset_dirty_bitmap();
    vmm.vm.reset_dirty_epoch();

    apply_device_states(vmm, &state)?;
    vmm.device_manager
        .acpi_devices
        .vmgenid
        .refresh_generation(vmm.vm.guest_memory())
        .map_err(RollbackError::Devices)?;
    #[cfg(target_arch = "x86_64")]
    vmm.device_manager
        .acpi_devices
        .vmclock
        .post_load_update(vmm.vm.guest_memory());
    timings.devices = micros(phase);
    vmm.device_manager
        .mmio_devices
        .for_each_virtio_device(|_, _, mmio| {
            let transport = mmio.inner.lock().expect("Poisoned lock");
            let dev = transport.device();
            let mut d = dev.lock().expect("Poisoned lock");
            if d.is_activated() {
                d.mark_queue_memory_dirty(vmm.vm.guest_memory())
            } else {
                Ok(())
            }
        })
        .map_err(|err: crate::devices::virtio::queue::QueueError| {
            RollbackError::Devices(format!("marking queue memory dirty: {err}"))
        })?;

    // Phase 10, kicking the devices to reprocess their (rewound) queues,
    // happens inside resume_vm — it kicks unconditionally on every resume.

    timings.total = micros(start);

    Ok(RollbackResponse {
        restored_pages,
        restored_bytes,
        timings_us: timings,
    })
}

/// Invalidate KVM's cached translations after rewinding guest page tables.
/// KVM_ARM_VCPU_INIT does not guarantee a stage-1/combined TLB invalidation
/// on hosts with stage-2 FWB. Dirty-log write protection can hide this when
/// tracking is enabled; without it an old translation may access a page that
/// belongs to a different object in the restored timeline. Changing the host
/// VMA permissions sends an MMU notifier invalidation to KVM. No vCPU runs
/// while permissions are changed, and the mappings/UFFD registrations survive.
///
/// Runs on a helper thread overlapped with the vCPU restore. A guest-memory
/// access inside the briefly-PROT_NONE window would fail, so the caller must
/// join the thread before restoring the GIC/ITS tables or rebuilding queues.
/// The regions arrive as raw
/// (address, length) pairs so the thread owns no borrow of the VMM; the
/// mappings outlive it because rollback owns the Vmm throughout.
#[cfg(target_arch = "aarch64")]
fn invalidate_guest_translations(regions: &[(usize, usize)]) -> Result<(), RollbackError> {
    for &(address, length) in regions {
        let address = address as *mut libc::c_void;
        // SAFETY: the region owns this page-aligned mapping, and every vCPU
        // and device is paused until rollback has completed.
        if unsafe { libc::mprotect(address, length, libc::PROT_NONE) } != 0 {
            return Err(RollbackError::Memory(format!(
                "invalidating guest mappings: {}",
                std::io::Error::last_os_error()
            )));
        }
        // SAFETY: restore the original read/write access on the same mapping.
        if unsafe { libc::mprotect(address, length, libc::PROT_READ | libc::PROT_WRITE) } != 0 {
            return Err(RollbackError::Memory(format!(
                "restoring guest mapping permissions: {}",
                std::io::Error::last_os_error()
            )));
        }
    }
    Ok(())
}

/// Checks that the snapshot describes the running microVM: same vCPUs, same
/// memory size, same device set. Rollback writes state onto live objects — a
/// topology difference means those objects do not exist or differ, which a
/// rebuild-from-snapshot handles and an in-place write cannot.
fn validate_topology(vmm: &Vmm, state: &MicrovmState, mem_size: u64) -> Result<(), RollbackError> {
    let fail = |msg: String| Err(RollbackError::Validation(msg));

    if state.vcpu_states.len() != vmm.vcpus_handles.len() {
        return fail(format!(
            "snapshot has {} vcpus, microVM has {}",
            state.vcpu_states.len(),
            vmm.vcpus_handles.len()
        ));
    }

    if vmm.device_manager.pci_devices.pci_segment.is_some()
        || state.device_states.pci_state.pci_enabled
    {
        return fail("PCI devices cannot be rolled back in place".to_string());
    }
    if !state.device_states.mmio_state.pmem_devices.is_empty()
        || state.device_states.mmio_state.memory_device.is_some()
    {
        return fail("pmem and hotplug memory cannot be rolled back in place".to_string());
    }
    if vmm
        .vm
        .guest_memory()
        .iter()
        .any(|r| r.region_type != crate::vstate::memory::GuestRegionType::Dram)
    {
        return fail("hotpluggable memory cannot be rolled back in place".to_string());
    }
    if vmm.vm.guest_memory().describe() != state.vm_state.memory {
        return fail("snapshot memory layout differs from running VM".to_string());
    }
    let genid = &vmm.device_manager.acpi_devices.vmgenid;
    let saved_genid = &state.device_states.acpi_state.vmgenid;
    if genid.guest_address.0 != saved_genid.addr || genid.gsi != saved_genid.gsi {
        return fail("VMGenID resources differ from running VM".into());
    }
    let snapshot_mem = state.vm_info.mem_size_mib * 1024 * 1024;
    if snapshot_mem != mem_size {
        return fail(format!(
            "snapshot guest memory is {snapshot_mem} bytes, microVM has {mem_size}"
        ));
    }

    if state.device_states.mmio_state.balloon_device.is_some() {
        return fail("snapshot contains a balloon device".to_string());
    }
    if state.device_states.mmio_state.vsock_device.is_some() {
        return fail("snapshot contains a vsock device".to_string());
    }

    // Collect the live virtio device set.
    let mut live: Vec<(u32, String, bool)> = Vec::new();
    vmm.device_manager
        .mmio_devices
        .for_each_virtio_device(|ty, id, mmio| {
            let transport = mmio.inner.lock().expect("Poisoned lock");
            let dev = transport.device();
            let activated = dev.lock().expect("Poisoned lock").is_activated();
            live.push((*ty, id.clone(), activated));
            Ok::<(), std::convert::Infallible>(())
        })
        .unwrap();

    if live
        .iter()
        .any(|(ty, _, _)| *ty == TYPE_BALLOON || *ty == TYPE_VSOCK)
    {
        return fail("microVM has a balloon or vsock device".to_string());
    }

    let expect_device = |ty: u32, id: &str, activated: bool| -> Result<(), RollbackError> {
        match live.iter().find(|(t, i, _)| *t == ty && i == id) {
            None => Err(RollbackError::Validation(format!(
                "snapshot device {id} (type {ty}) does not exist in the microVM"
            ))),
            Some((_, _, live_activated)) if *live_activated != activated => {
                Err(RollbackError::Validation(format!(
                    "device {id}: snapshot activated={activated}, live activated={live_activated}"
                )))
            }
            Some(_) => Ok(()),
        }
    };

    let mut snapshot_count = 0;
    for block in &state.device_states.mmio_state.block_devices {
        snapshot_count += 1;
        let virtio_state = block.device_state.virtio_state().ok_or_else(|| {
            RollbackError::Validation(format!(
                "device {}: vhost-user block cannot be rolled back in place",
                block.device_id
            ))
        })?;
        expect_device(TYPE_BLOCK, &block.device_id, virtio_state.activated)?;
    }
    for net in &state.device_states.mmio_state.net_devices {
        snapshot_count += 1;
        expect_device(
            TYPE_NET,
            &net.device_id,
            net.device_state.virtio_state().activated,
        )?;
    }
    if let Some(entropy) = &state.device_states.mmio_state.entropy_device {
        snapshot_count += 1;
        expect_device(
            TYPE_RNG,
            &entropy.device_id,
            entropy.device_state.virtio_state().activated,
        )?;
    }

    if snapshot_count != live.len() {
        return fail(format!(
            "snapshot describes {snapshot_count} virtio devices, microVM has {}",
            live.len()
        ));
    }

    Ok(())
}

/// Drains in-flight device I/O so no completion lands after the state has
/// been rewound: block waits out its async engine, net reads and discards
/// whatever the tap buffered — those frames arrived for the timeline being
/// discarded.
fn quiesce_devices(vmm: &mut Vmm) -> Result<(), RollbackError> {
    vmm.device_manager
        .mmio_devices
        .for_each_virtio_device(|ty, _, mmio| {
            let transport = mmio.inner.lock().expect("Poisoned lock");
            let mut d = transport.locked_device();
            match *ty {
                TYPE_BLOCK => {
                    d.as_mut_any()
                        .downcast_mut::<crate::devices::virtio::block::device::Block>()
                        .expect("block device downcast")
                        .prepare_save();
                }
                TYPE_NET => {
                    let net = d
                        .as_mut_any()
                        .downcast_mut::<crate::devices::virtio::net::Net>()
                        .expect("net device downcast");
                    // Frames the tap buffered were sent to the timeline being
                    // discarded; read them out so they cannot surface after
                    // the rewind. The tap is non-blocking — stop on error
                    // (EAGAIN) or a sane cap.
                    let fd = net.tap.as_raw_fd();
                    let mut buf = [0u8; 65562];
                    for _ in 0..4096 {
                        // SAFETY: fd is a valid tap fd and buf is a valid
                        // writable buffer of the stated length.
                        let n = unsafe { libc::read(fd, buf.as_mut_ptr().cast(), buf.len()) };
                        if n <= 0 {
                            break;
                        }
                    }
                }
                _ => {}
            }
            Ok::<(), std::convert::Infallible>(())
        })
        .unwrap();

    Ok(())
}

/// Writes the current live dirty bitmap (pages dirtied since the last
/// snapshot or rollback) to `path` in the FCDB sidecar format.
///
/// Requires the microVM to be paused. KVM's read is destructive, so the
/// result is folded into the userspace bitmap first — the same invariant
/// rollback's Phase 3 maintains: whatever happens next, the next Diff
/// snapshot or rollback still sees the full set.
///
/// With dirty tracking off (`track_dirty_pages == false`) no KVM dirty log
/// exists to read; every page is potentially dirty then, so an all-ones
/// bitmap is written instead.
pub fn save_dirty_bitmap(
    vmm: &mut Vmm,
    path: &std::path::Path,
    track_dirty_pages: bool,
    allow_running: bool,
) -> Result<(), RollbackError> {
    match vmm.instance_info.state {
        VmState::Paused => {}
        VmState::Running if allow_running => {}
        VmState::Faulted => return Err(RollbackError::Faulted),
        _ => return Err(RollbackError::NotPaused),
    }

    let page_size =
        get_page_size().map_err(|err| RollbackError::Validation(format!("page size: {err}")))?;
    let mem_size: u64 = vmm.vm.guest_memory().iter().map(|r| r.len()).sum();
    let total_pages = u64_to_usize(mem_size) / page_size;

    let words = if track_dirty_pages {
        let kvm_bitmap: DirtyBitmap = vmm
            .vm
            .get_dirty_bitmap(vmm.page_size)
            .map_err(|err| RollbackError::DirtyBitmap(err.to_string()))?;
        vmm.vm
            .guest_memory()
            .store_dirty_bitmap(&kvm_bitmap, page_size);

        userspace_bitmap_flat(vmm.vm.guest_memory(), page_size, total_pages)
    } else {
        let mut words = vec![u64::MAX; total_pages.div_ceil(64)];
        let rem = total_pages % 64;
        if rem != 0 {
            let last = words.len() - 1;
            words[last] = (1u64 << rem) - 1;
        }
        words
    };

    let data = serialize_dirty_bitmap(&words, page_size, total_pages);
    std::fs::write(path, data).map_err(|err| RollbackError::BitmapWrite(err.to_string()))?;

    Ok(())
}

/// Builds a flat page bitmap (file-offset indexed, regions tiled) from the
/// userspace dirty bitmaps of all regions.
fn userspace_bitmap_flat(
    guest_memory: &GuestMemoryMmap,
    page_size: usize,
    total_pages: usize,
) -> Vec<u64> {
    let mut flat = vec![0u64; total_pages.div_ceil(64)];
    let mut region_start_page = 0usize;

    for region in guest_memory.iter() {
        let region_pages = u64_to_usize(region.len()) / page_size;
        if let Some(bitmap) = region.bitmap() {
            for page in 0..region_pages {
                if bitmap.dirty_at(page * page_size) {
                    let flat_page = region_start_page + page;
                    flat[flat_page / 64] |= 1u64 << (flat_page % 64);
                }
            }
        }
        region_start_page += region_pages;
    }

    flat
}

/// Writes the snapshot's device state onto the live devices: virtio queues,
/// negotiated features and interrupt status through the `VirtioDevice` trait,
/// transport registers onto the live `MmioTransport`. Every host resource —
/// eventfds, irqfd/ioeventfd registrations, the tap, disk fds — stays.
fn apply_device_states(vmm: &mut Vmm, state: &MicrovmState) -> Result<(), RollbackError> {
    for block in &state.device_states.mmio_state.block_devices {
        let virtio_state = block.device_state.virtio_state().ok_or_else(|| {
            RollbackError::Devices(format!(
                "device {}: vhost-user block cannot be rolled back in place",
                block.device_id
            ))
        })?;
        apply_one_device(
            vmm,
            TYPE_BLOCK,
            &block.device_id,
            virtio_state,
            &block.transport_state,
        )?;
    }
    for net in &state.device_states.mmio_state.net_devices {
        apply_one_device(
            vmm,
            TYPE_NET,
            &net.device_id,
            net.device_state.virtio_state(),
            &net.transport_state,
        )?;
        apply_net_rx_cache(
            vmm,
            &net.device_id,
            net.device_state
                .rx_buffers_state()
                .parsed_descriptor_chains_nr,
            net.device_state.rx_buffers_state().used_descriptors,
            net.device_state.rx_buffers_state().used_bytes,
        )?;
    }
    if let Some(entropy) = &state.device_states.mmio_state.entropy_device {
        apply_one_device(
            vmm,
            TYPE_RNG,
            &entropy.device_id,
            entropy.device_state.virtio_state(),
            &entropy.transport_state,
        )?;
    }

    log_queue_diagnostics(vmm);

    Ok(())
}

/// Logs every activated virtio device's queue positions after the apply.
///
/// The rare post-rollback hang (guest idle, RX dead) leaves no evidence once
/// the sandbox is torn down; one line per device here lets a reproduction be
/// diagnosed from the log alone. avail/used are read from (reverted) guest
/// memory exactly the way the device reads them.
pub(crate) fn log_queue_diagnostics(vmm: &Vmm) {
    vmm.device_manager
        .mmio_devices
        .for_each_virtio_device(|ty, id, mmio| {
            let transport = mmio.inner.lock().expect("Poisoned lock");
            let mut d = transport.locked_device();
            if !d.is_activated() {
                return Ok::<(), std::convert::Infallible>(());
            }
            let mut parts: Vec<String> = Vec::new();
            for (i, q) in d.queues().iter().enumerate() {
                parts.push(format!(
                    "q{i} avail={} next_avail={} next_used={} pending={}",
                    q.avail_ring_idx_get(),
                    q.next_avail.0,
                    q.next_used.0,
                    q.len(),
                ));
            }
            if *ty == TYPE_NET {
                if let Some(net) = d
                    .as_mut_any()
                    .downcast_mut::<crate::devices::virtio::net::Net>()
                {
                    parts.push(format!(
                        "rx_buffer parsed={} used_desc={} used_bytes={}",
                        net.rx_buffer.parsed_descriptors.len(),
                        net.rx_buffer.used_descriptors,
                        net.rx_buffer.used_bytes,
                    ));
                }
            }
            info!("rollback: device {id} (type {ty}) {}", parts.join(" | "));
            Ok::<(), std::convert::Infallible>(())
        })
        .unwrap();
}

/// Rebuilds the net device's parsed-RX-descriptor cache after the queues were
/// rewound.
///
/// apply_one_device rewinds the queue indices, but the live device still holds
/// descriptor chains it parsed out of the avail ring on the timeline being
/// discarded. Those ring pages have just been reverted, so the cached heads no
/// longer describe buffers the guest believes it posted: the first frame
/// completed after the rewind writes a used entry carrying a stale descriptor
/// id, the guest driver rejects it ("id N is not a head!"), and RX wedges for
/// good. The process-replacing restore never hits this because it builds the
/// device from scratch; in place the same steps have to be redone on the live
/// object.
fn apply_net_rx_cache(
    vmm: &Vmm,
    id: &str,
    parsed_descriptor_chains_nr: u16,
    used_descriptors: u16,
    used_bytes: u32,
) -> Result<(), RollbackError> {
    let bus_device = vmm
        .device_manager
        .mmio_devices
        .get_virtio_device(TYPE_NET, id)
        .ok_or_else(|| RollbackError::Devices(format!("device {id} disappeared")))?;
    let transport = bus_device.inner.lock().expect("Poisoned lock");
    let mut device = transport.locked_device();
    device
        .as_mut_any()
        .downcast_mut::<crate::devices::virtio::net::Net>()
        .expect("net device downcast")
        .rollback_rx_buffers(parsed_descriptor_chains_nr, used_descriptors, used_bytes)?;

    Ok(())
}

fn apply_one_device(
    vmm: &Vmm,
    ty: u32,
    id: &str,
    virtio_state: &crate::devices::virtio::persist::VirtioDeviceState,
    transport_state: &MmioTransportState,
) -> Result<(), RollbackError> {
    let bus_device = vmm
        .device_manager
        .mmio_devices
        .get_virtio_device(ty, id)
        .ok_or_else(|| RollbackError::Devices(format!("device {id} disappeared")))?;

    let mut transport = bus_device.inner.lock().expect("Poisoned lock");

    // Transport registers first — plain field writes, no side effects.
    transport.apply_state(transport_state);

    let mut device = transport.locked_device();

    // Rebuild the queues from the snapshot against current guest memory (the
    // memory was reverted before this, so ring contents and indices are of
    // the same moment) and copy them onto the live queue objects.
    let expected_queues = device.queues().len();
    let expected_max_size = device
        .queues()
        .first()
        .map(|q| q.max_size)
        .unwrap_or_default();
    let queues = virtio_state
        .build_queues_checked(
            vmm.vm.guest_memory(),
            ty,
            expected_queues,
            expected_max_size,
        )
        .map_err(|err| RollbackError::Devices(format!("device {id} queues: {err}")))?;
    for (live, snapshot) in device.queues_mut().iter_mut().zip(queues) {
        *live = snapshot;
    }

    device.set_acked_features(virtio_state.acked_features);
    device.interrupt_status().store(
        transport_state.interrupt_status,
        std::sync::atomic::Ordering::SeqCst,
    );

    Ok(())
}

#[cfg(all(test, target_arch = "aarch64"))]
mod tests {
    use std::io::Write;
    use std::time::{Duration, Instant};

    use super::*;
    use crate::EventManager;
    use crate::builder::build_microvm_for_boot;
    use crate::persist::{VmInfo, create_snapshot};
    use crate::resources::VmResources;
    use crate::seccomp::get_empty_filters;
    use crate::vmm_config::boot_source::BootSourceConfig;
    use crate::vmm_config::instance_info::InstanceInfo;
    use crate::vmm_config::machine_config::MachineConfigUpdate;
    use crate::vmm_config::snapshot::{CreateSnapshotParams, SnapshotType};
    use crate::vstate::memory::{Bytes, GuestAddress};
    use vmm_sys_util::tempfile::TempFile;

    #[test]
    fn test_checkpoint_kvm_roundtrip() {
        // A tiny ARM64 Image writes one guest RAM word, then spins. Running
        // it after rollback proves that both RAM and the vCPU PC were rewound.
        let marker = GuestAddress(0x8020_0000);
        let mut image = vec![0u8; 80];
        image[..4].copy_from_slice(&0x14000010u32.to_le_bytes()); // b +64
        image[8..16].copy_from_slice(&0x80000u64.to_le_bytes());
        image[16..24].copy_from_slice(&80u64.to_le_bytes());
        image[56..60].copy_from_slice(&0x644d5241u32.to_le_bytes());
        for (index, opcode) in [0xd2b00401u32, 0xd2800b40, 0xf9000020, 0x14000000]
            .iter()
            .enumerate()
        {
            image[64 + 4 * index..68 + 4 * index].copy_from_slice(&opcode.to_le_bytes());
        }
        let kernel = TempFile::new().unwrap();
        kernel.as_file().write_all(&image).unwrap();
        for track in [true, false] {
            let mut resources = VmResources::default();
            resources.balloon = crate::vmm_config::balloon::BalloonBuilder::new();
            resources
                .build_boot_source(BootSourceConfig {
                    kernel_image_path: kernel.as_path().to_str().unwrap().into(),
                    initrd_path: None,
                    boot_args: None,
                })
                .unwrap();
            resources
                .update_machine_config(&MachineConfigUpdate {
                    mem_size_mib: Some(16),
                    track_dirty_pages: Some(track),
                    ..Default::default()
                })
                .unwrap();
            let info = VmInfo::from(&resources);
            let mut events = EventManager::new().unwrap();
            let vmm = build_microvm_for_boot(
                &InstanceInfo::default(),
                &resources,
                &mut events,
                &get_empty_filters(),
            )
            .unwrap();
            let mut vm = vmm.lock().unwrap();
            let state = TempFile::new().unwrap();
            let mem = TempFile::new().unwrap();
            let bitmap = TempFile::new().unwrap();
            let params = CreateSnapshotParams {
                snapshot_type: SnapshotType::Full,
                snapshot_path: state.as_path().into(),
                mem_file_path: Some(mem.as_path().into()),
                dirty_bitmap_path: Some(bitmap.as_path().into()),
            };
            create_snapshot(&mut vm, &info, &params).unwrap();
            let (_, pages, words) =
                deserialize_dirty_bitmap(&std::fs::read(bitmap.as_path()).unwrap()).unwrap();
            assert_eq!(pages, 16 * 1024 * 1024 / crate::arch::host_page_size());
            assert_eq!(
                words.iter().map(|w| w.count_ones() as usize).sum::<usize>(),
                pages
            );
            for _ in 0..2 {
                vm.resume_vm().unwrap();
                let timeout = Instant::now() + Duration::from_secs(2);
                while vm.vm.guest_memory().read_obj::<u64>(marker).unwrap() != 0x5A {
                    assert!(Instant::now() < timeout, "guest did not execute");
                    std::thread::sleep(Duration::from_millis(1));
                }
                vm.pause_vm().unwrap();
                let live = TempFile::new().unwrap();
                save_dirty_bitmap(&mut vm, live.as_path(), track, false).unwrap();
                let result = rollback_snapshot(
                    &mut vm,
                    &RollbackSnapshotParams {
                        snapshot_path: state.as_path().into(),
                        mem_file_path: Some(mem.as_path().into()),
                        revert_bitmap_path: None,
                        resume_vm: false,
                    },
                    track,
                )
                .unwrap();
                assert!(result.restored_pages > 0);
                if !track {
                    assert_eq!(result.restored_pages as usize, pages);
                }
                assert_eq!(vm.vm.guest_memory().read_obj::<u64>(marker).unwrap(), 0);
                assert_eq!(vm.instance_info.state, VmState::Paused);
            }
            vm.instance_info.state = VmState::Faulted;
            assert!(vm.resume_vm().is_err());
            assert!(vm.pause_vm().is_err());
            assert!(save_dirty_bitmap(&mut vm, bitmap.as_path(), track, false).is_err());
        }
    }
}
