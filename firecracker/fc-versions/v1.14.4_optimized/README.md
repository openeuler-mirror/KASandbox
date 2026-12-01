# v1.14.4_optimized

The Firecracker binary of this tree for Kunpeng 950 nodes (aarch64), used through
the usual fc-versions layout: `$FIRECRACKER_VERSIONS_DIR/v1.14.4_optimized/arm64/firecracker`.

## Source

e2b-dev/firecracker, branch `firecracker-v1.14-direct-mem`, commit `621718e6`
(a descendant of the v1.14.4 release `97e11994`), with these patches applied in
order:

1. keep memfd guest memory and hole punching, drop write protection;
2. register memfd-backed huge page memory for minor faults;
3. optionally take a pre-opened TAP queue from the parent (`FC_TAP_FD`, `FC_TAP_OFFLOAD`);
4. buffer the microVM state file write;
5. document the added switches;
6. optionally skip the fsync of the microVM state file (`FC_SNAPSHOT_SKIP_FSYNC`);
7. optionally grow the main thread stack before a snapshot load (`FC_PREGROW_STACK_KB`).

The patches were kept in this repository as `firecracker/fc-versions/patches`
until the commit that added this directory; its parent has them.

## Build

`cargo zigbuild --release -p firecracker --target aarch64-unknown-linux-musl`
(Rust 1.89.0, zig 0.14.1), then `objcopy --strip-debug` (the symbols are kept).

- size: 3211328 bytes
- sha256: `826aeefb7b2b951aa39455be31039e1e1d5247953300d16ddd61329f0d828389`

## Use

On every node, next to the versions the templates were built with:

1. copy `arm64/firecracker` to `$FIRECRACKER_VERSIONS_DIR/v1.14.4_optimized/arm64/firecracker`
   (`FIRECRACKER_VERSIONS_DIR` defaults to `/fc-versions`);
2. set `DEFAULT_FIRECRACKER_VERSION=v1.14.4_optimized` in the orchestrator environment:
   new template builds use this binary;
3. map the v1.14 line to it: the flag `firecracker-versions` set to
   `{"v1.14":"v1.14.4_optimized"}`, in LaunchDarkly or, without it, in
   `E2B_FF_OVERRIDES` (`"firecracker-versions":{"v1.14":"v1.14.4_optimized"}`,
   next to the other flags). A template build records `v1.14.4_optimized`, and a
   resume looks its line up in this flag; without the mapping the default one
   sends the v1.14 line to the stock `v1.14.4`.

Templates built before step 2 keep the version they recorded. A bare version
such as `v1.14.4`, which a build records without `DEFAULT_FIRECRACKER_VERSION`,
has no line in the flag, so their sandboxes keep running
`$FIRECRACKER_VERSIONS_DIR/v1.14.4`; rebuild them to move them to this binary.

The flags `use-memfd` and `uffd-minor` need this binary (patches 1 and 2). The
environment switches it reads are listed in `docs/SWITCHES.md` (`FC_*`).
