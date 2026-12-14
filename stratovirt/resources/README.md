# StratoVirt guest resources

StratoVirt boots Linux sandboxes on the aarch64 `virt` machine (PL011 UART,
`console=ttyAMA0`) and the x86_64 `q35` machine (8250 UART, `console=ttyS0`),
with virtio PCI devices (`virtio-blk-pci`, `virtio-net-pci`, `virtio-rng-pci`,
`vhost-vsock-pci`). The stock E2B kernel used by Firecracker
(`/fc-kernels/vmlinux-6.1.158/vmlinux.bin`) is a microVM kernel without PCI
(and without PL011 on aarch64), so StratoVirt uses its own kernel from
`/stratovirt-kernels/vmlinux-6.1.158/vmlinux.bin` (`STRATOVIRT_KERNELS_DIR`).
Both kernels use the same kernel version key, so templates keep the default
`vmlinux-6.1.158` kernel version and the orchestrator picks the directory from
the VMM type.

## Kernel

| Item | Value |
| --- | --- |
| Source | `https://github.com/amazonlinux/linux.git`, tag `microvm-kernel-6.1.158-15.288.amzn2023` (`c2b7f640ec01cb093c6ba9e08b7ebcb400741bb4`) |
| Base configs | `guest_configs/e2b-aarch64-6.1.158.config` and `guest_configs/e2b-x86_64-6.1.158.config`, copied unchanged from `configs/{arm64,x86_64}/6.1.158.config` of `https://github.com/e2b-dev/fc-kernels` (Apache-2.0, commit `82a58ea`) |
| StratoVirt options (aarch64) | `guest_configs/stratovirt-virt-aarch64.config` (PCI, generic ECAM host, MSI, virtio-pci, PL011 console; BTF off; produces `Image`) |
| StratoVirt options (x86_64) | `guest_configs/stratovirt-q35-x86_64.config` (PCI, MMCONFIG/ECAM, MSI, virtio-pci; 8250 console already in base; BTF off; produces `bzImage`) |

The source and base configs are the ones the stock Firecracker kernels were
built from, so the StratoVirt kernels only differ by the options above and the
dependencies `olddefconfig` adds for them.

Build on an aarch64 or x86_64 host with gcc, make, bc, bison, flex, perl, git
and the openssl and libelf development headers:

```bash
./rebuild.sh kernels 6.1.158
# Output: <arch>/vmlinux-6.1.158/vmlinux.bin (+ .config and .sha256)
sudo install -D -m 0755 "$(uname -m)"/vmlinux-6.1.158/vmlinux.bin /stratovirt-kernels/vmlinux-6.1.158/vmlinux.bin
```

The deployment package ships the kernel as `bin/vmlinux-stratovirt.bin`, and
`deploy/init-client.sh` installs it into `/stratovirt-kernels`.
