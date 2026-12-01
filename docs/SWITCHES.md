# Environment switches

This page lists the environment variables that this tree adds on top of the
packaged 2026.30 release (src-openeuler/e2b-infra), read by the orchestrator, its
`fc-netns-exec` helper and Firecracker, together with a few variables of the
packaged release whose handling changed or that the new ones depend on (marked
"packaged").

The orchestrator reads them from its own environment, the `env` block of the
Nomad job or the container environment, and most of them once at start; change
them with a restart. `fc-netns-exec` and Firecracker inherit the orchestrator's
environment.

Where the code is: what this tree changes in a package of the packaged release
is in the files it changes, and a new feature is in a file of its own in that
package (such as `fc/spawner.go`, `block/numa_mirror.go` or
`network/tap_keeper.go`). `packages/shared/pkg/perftrace` and
`packages/shared/pkg/numaspread` are new packages. Firecracker is not changed in
this tree: the prebuilt binary `firecracker/fc-versions/v1.14.4_optimized`
carries the Firecracker changes, and its README says how it is built and how a
node selects it (`DEFAULT_FIRECRACKER_VERSION` and the `firecracker-versions`
flag).

Unless a row says otherwise:

- A switch is on only when set to `1`. Any other value, or none, leaves it off.
- A number that does not parse, or is out of the range given, is read as the
  default.
- The default is the behaviour of the packaged release. Every new switch is off
  by default; `E2B_FC_START_RETRIES` is the exception, see its row.

The "Needs" column names what a switch has no effect without.

At start the orchestrator checks its environment against the switches of this
page. It logs an error `switch misconfigured` for each value a switch does not
take (such as `E2B_TAP_HOLD=true`, which leaves it off) and for each switch that
is on without one it needs, a warning naming the `E2B_` variables that are no
switch (a misspelled name), and one line `effective switches` with every
switch set. The gauge `orchestrator.config.switch{name,value}` reports the same
set.

## Start limits

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `MAX_STARTING_INSTANCES_PER_NODE` (packaged) | the flag `max-starting-instances-per-node`, 30 | positive integer | Sandbox starts that may run at once on the node (creates from a template, resumes from a snapshot, checkpoints); the others wait up to the acquire timeout (a create: `E2B_START_SLOT_WAIT_MS`) and then fail with ResourceExhausted. A positive value overrides the flag, which is then no longer refreshed. A value that does not parse is logged as an error and the flag is used; 0 or a negative value makes the orchestrator fail at start. | |
| `MAX_STARTING_INSTANCES_SCOPE` | `create` | `create`, `vm`, `restore`; any other value is `create` | How much of a create from a template holds its starting slot: the whole create; from the start until the VM runs, leaving the envd wait outside; or only from the snapshot load until the VM runs. With `restore` the Firecracker starts are not bounded, which was slower on Kunpeng 950. | |
| `E2B_MAX_INFLIGHT_CREATES` | no cap | integer; 0 or less is no cap; a value that is not a number makes the orchestrator fail at start | Creates and resumes in flight on the node, counted from before the starting slot until Create returns. It bounds the envd wait once the starting slot is given back early (`MAX_STARTING_INSTANCES_SCOPE=vm`, `E2B_SNAPSHOT_SLOT_SCOPE_VM=1`). A checkpoint that resumes a new Firecracker counts from its resume with `E2B_CHECKPOINT_SLOT_AT_RESUME=1`, and as a whole with only `E2B_SNAPSHOT_SLOT_SCOPE_VM=1`; an in-place checkpoint never counts. A create waits for this slot before the starting slot, and holds no starting slot meanwhile. | |
| `E2B_START_SLOT_WAIT_MS` | 300000 (the acquire timeout) | positive integer, in ms; 0, negative or not a number is the default | How long a create, from a template or from a snapshot, waits for its in-flight slot and its starting slot together before it is refused with ResourceExhausted. The default is as long as the api's own deadline, so a create queued on a saturated node was never placed elsewhere; 10000-20000 lets the api try another node. Checkpoints and the prefetch harvest keep their own waits. The gauge `orchestrator.sandbox.start_slots{slot,state}` reports the slots held, the limit and the requests waiting, for the starting and the in-flight slots. | |
| `E2B_SNAPSHOT_SLOT_SCOPE_VM` | off | `1` | A resume from a snapshot and a checkpoint hold their starting slot only until the VM runs, as `MAX_STARTING_INSTANCES_SCOPE=vm` does for creates from a template. | |
| `E2B_CHECKPOINT_SLOT_AT_RESUME` | off | `1` | A checkpoint that resumes a new Firecracker takes its starting slot right before that resume instead of at the beginning, so its pause half holds none. It still waits, at most 10 s, for a free slot before the pause, giving it back at once, so a full node refuses it with ResourceExhausted while the sandbox is untouched. After the snapshot the resume waits at most 60 s for its slots and then goes ahead without them, since failing there would lose the sandbox. | |

## Start chain

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_FC_NETNS_EXEC_HELPER` (packaged) | `/opt/e2b-infra/bin/fc-netns-exec` | path | The `fc-netns-exec` binary. Each feature of the helper is probed at start; when a probe fails, the start chain keeps the older steps for that feature, down to `ip netns exec` when the helper is missing. Use the helper built from the same tree as the orchestrator. | |
| `E2B_FC_PREPARE_VM` (packaged) | on | `0`, `false`, `no`, `off` turn it off | `fc-netns-exec --prepare-vm` makes the mounts, directories and links of a start with system calls instead of five tool processes. | |
| `E2B_FC_DIRECT_HELPER` | off | `1`, `true`, `yes`, `on` | A resume starts `fc-netns-exec` directly; the helper enters the pinned mount namespace and copies a private one itself, saving the `nsenter` and `unshare` execs. Firecracker still runs in its own mount namespace and the slot's network namespace. | `E2B_FC_PREPARE_VM` on |
| `E2B_FC_SLIM_MOUNT_NS` | off | `1` | The holder of the pinned mount namespace also unmounts the system mounts Firecracker never uses, each start copies it without making it private again, and the helper skips `mount --make-rprivate /`. Each of those steps walks the mount table under the global `namespace_sem`. Without it the holder only unmounts `/run/netns`. | |
| `E2B_FC_START_RETRIES` | 1 | 0 to 5; `0`, `off`, `false` and `no` disable it; above 5 is read as 5 and any other value as 1, both logged once as a warning | A resume whose Firecracker, or the helper that execs it, fails by itself before the VM runs is retried as a whole, at most N times, after the cleanup of the failed attempt and a random wait (10-20 ms before the first retry, doubling up to 100-200 ms), so that the starts a burst failed do not retry into the same burst. "By itself" means the output or the Firecracker API error says a thread could not be created, or the process died of a signal other than SIGTERM and SIGKILL; SIGTERM and SIGKILL are never retried, since a stop, the OOM killer and a cgroup kill cannot be told apart. Cold boots are not retried. Each such exit logs `firecracker exited by itself during sandbox start`. | |
| `E2B_FC_EXIT_NETPOLL` | off | `1` | The goroutine that waits for Firecracker to exit parks on a non-blocking pidfd in the Go runtime's network poller and reaps the process only after it has exited, instead of sitting in a blocking `waitid` for the whole life of the VM. A goroutine in a blocking system call keeps its P until sysmon takes it back, which waits up to 10 ms while another P is idle or a thread spins; at 100 concurrent resumes these waits held about a third of the Ps at the start of a batch. When the pidfd cannot be opened non-blocking or polled, the wait blocks as without the switch. | |
| `SOCKET_WAIT_MODE` | polling every 10 ms | `inotify` | Waits for the Firecracker and uffd socket files by watching their directory. Falls back to polling when inotify cannot be used. | |
| `SOCKET_WAIT_TIMEOUT_SECONDS` (packaged) | 300 | positive integer | Upper bound of each socket wait, independent of the caller's deadline; an explicit cancellation still ends the wait. A value that does not parse, or is 0 or less, is read as 300 and logged once as a warning. | |
| `E2B_FC_SPAWNER` | off | 1 to 16 | Starts Firecracker from N small spawner processes, the orchestrator binary run again with only its control socket, which take the starts in turn instead of the orchestrator forking itself. A spawner forks with `CLONE_PARENT`, so Firecracker is still a child of the orchestrator; fewer forks share one descriptor table. A start that cannot reach a spawner falls back to the plain start. | |

## Network slots and firewall

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_SLOT_DISABLE_IPV6` | off | `1` | Turns IPv6 off in each slot's network namespace and on the host end of its veth, so slot interfaces add no link-local addresses and neighbour entries; attaching a tap scans the host-wide neighbour table under rtnl. Without it, raise the IPv6 `gc_thresh1` to `gc_thresh3` together with the IPv4 ones. | |
| `E2B_VETH_SINGLE_QUEUE` | off | `1` | Creates each slot veth with one TX and one RX queue per end, instead of one per CPU shrunk back to one after registration; the shrink waits for an RCU expedited grace period under rtnl. | |
| `E2B_NETWORK_POOL_QUIET_MS` | 0 | 0 or more, in ms | While the new-slot pool holds at least a quarter of its capacity, the refill waits until no slot has been taken or returned for N ms before building the next one. 0 refills on every take. | |
| `E2B_TAP_HOLD` | off | `1` | One long-running `fc-netns-exec --tap-keeper` process per node holds the tap queue of every slot, outside the orchestrator's descriptor table. A Firecracker restored from a snapshot gets a copy of its slot's queue (`FC_TAP_FD`) instead of opening the tap by name, so neither the restore nor the exit takes rtnl for the tap. A Firecracker binary that does not read `FC_TAP_FD` is detected and opens the tap by name. | a helper with `--tap-keeper` |
| `E2B_FW_PER_OP_CONN` | off | `1` | The slot firewall opens its netlink socket for each operation instead of keeping one per slot, so an idle pooled slot holds no descriptor in the orchestrator (about 800 with a full pool, copied by every fork). | |
| `E2B_FW_ASYNC_CLOSE` | off | `1` | Rule changes commit through a lasting socket that is closed in the background after the commit; the last close of a netfilter socket waits for an RCU grace period. | `E2B_FW_PER_OP_CONN` |
| `E2B_FW_KEEPER_CLOSE` | off | `1` | Lasting firewall sockets are passed to the tap keeper, which closes them 1 s later, so a Firecracker forked in the meantime never runs the release; creating and deleting the slot table take the same route. | `E2B_FW_PER_OP_CONN`, `E2B_TAP_HOLD` |
| `E2B_FW_STICKY_CONN` | off | `1` | Each slot firewall keeps one lasting socket, opened in the slot namespace by its first rule change, and commits every later rule change and the table delete through it. It is closed after the table delete, and when the pool hands the slot to a tenant without rules. A slot's next commit then no longer lands in the release of the previous operation's socket. | `E2B_FW_PER_OP_CONN` |
| `E2B_FW_CLOSE_GATE` | off | `1` | Before its next commit, a slot firewall waits in user space until the release of the last socket it left to a background close or to the tap keeper has returned, instead of queueing in the kernel behind it with the global `nfnl_lock` held. The wait ends with the operation's context, and after 10 s in any case, logged as a warning. | `E2B_FW_PER_OP_CONN` |
| `E2B_FW_STICKY_CT_FLUSH` | off | `1` | A deny-egress throwaway of the prefetch harvest empties the conntrack table of its slot namespace through the slot firewall's sticky socket instead of a netfilter socket of its own, whose release a Firecracker start forked meanwhile could otherwise run, waiting for an RCU grace period under the namespace's `commit_mutex`. When the request fails, the sticky socket is released and the flush goes through its own socket as before. | `E2B_FW_STICKY_CONN` |
| `E2B_HARVEST_DENIED_SLOTS` | off | `1` | Prefetch harvest throwaways take their slot without the original sandbox's egress rules, and a slot that still denies egress after a throwaway goes to a queue of its own, from which the next throwaway takes it without any nftables commit. The queue holds `E2B_HARVEST_MAX_CONCURRENT` slots, 64 when that is not set; when it is full, the slot is reset as usual. v1 pool only. | `pause-resume-prefetch-harvest` |
| `E2B_THROWAWAY_SLOT_RETURN_NOW` | off | `1` | The slot of a harvest throwaway returns to the pool as soon as its Firecracker has exited, instead of after `ReturnDelay`; a throwaway is not routed, so there is nothing to drain. | `pause-resume-prefetch-harvest` |

## NBD rootfs

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_NBD_ASYNC_TEARDOWN` | off | `1` | The rootfs close waits only for the writeback and the server stop; the NBD disconnect and the device return move to the background, each disconnect on a genetlink connection of its own. | |
| `E2B_NBD_SKIP_FLUSHBUF` | off | `1` | The rootfs close only fsyncs, without `BLKFLSBUF`, which drains the LRU caches on every CPU. The background disconnect drops the device cache before the device goes back to the pool. | `E2B_NBD_ASYNC_TEARDOWN` |
| `E2B_NBD_DISCONNECT_SHARED_CONN` | off | `1` | Keeps the background disconnects on the shared genetlink connection, one after another, so they do not enter the kernel together with the Firecracker exits of the same moment. | `E2B_NBD_ASYNC_TEARDOWN`; pair it with `E2B_NBD_CONNECT_OWN_CONN` |
| `E2B_NBD_CONNECT_OWN_CONN` | off | `1` | Each NBD connect opens its own genetlink connection, so connects reach the kernel together when the nbd module declares `parallel_ops`. | |
| `E2B_NBD_WRITE_BUF_POOL` | off | `1` | Reuses the payload buffers of NBD write requests (power-of-two classes from 4 KiB to 1 MiB, at most 64 MiB idle per class) and pre-faults the socket read buffer of each dispatcher, so the copy from the NBD socket no longer faults fresh heap pages inside the kernel, which takes the process-wide mmap_lock. Larger requests are allocated as before. | |
| `E2B_NBD_SOCK_SNDBUF` | system default | positive integer, bytes | Sets the send buffer of the socket end handed to the kernel (`SO_SNDBUFFORCE`, else `SO_SNDBUF` up to `net.core.wmem_max`). The kernel sends each NBD request from the thread that submitted it, a Firecracker thread for a guest disk flush, and that send waits whenever the default buffer (224 KiB on Kunpeng 950) is full; a stop's signal during the wait leaves a half-sent request that the 6.6.0-132 nbd driver can requeue under another tag, so the reply matches nothing and the connection is declared dead. | |
| `E2B_NBD_FAIL_FAST` | off | `1` | Disconnects an NBD device as soon as every handler serving its connections has stopped on its own, for instance after the kernel gave a connection up on a "Double reply on req". With one connection per device no command can be answered any more and each one fails with EIO after the 90 s I/O timeout, which a sync of the device, such as the rootfs close of a removed sandbox, waits out while holding the device and its pool slot; the disconnect fails them at once with the same error. Does nothing once the mount has started its own teardown. | |
| `E2B_NBD_CONNECT_CONN_POOL` | off | `1` | With `E2B_NBD_CONNECT_OWN_CONN=1`, keeps the genetlink connection of a finished NBD connect open for the next connect (at most 256 idle) instead of closing it on the resume path. Closing a netlink socket takes the netlink table lock for writing, which waits until no netlink broadcast is in progress on any CPU; while many sandboxes release their network slots at once their rtnetlink notifications overlap without a gap, and on Kunpeng 950 the close after a checkpoint's connect waited about 930 ms. A connection whose request failed, or one beyond the limit, is closed in the background. | |
| `E2B_NBD_QUIET_DISCONNECT` | off | `1` | When an NBD device is quiesced, stops its handlers with a read deadline instead of closing the server end of each socket pair, and closes that end only after the kernel has been asked to disconnect the device. Closed first, every device released logs two error lines ("Receive control failed (result -32)", "Send disconnect failed -32"); at the default console log level they are written to the console synchronously by the next thread that calls printk, and on Kunpeng 950 a batch of 100 pauses kept an nbd netlink call writing the serial console for about a second while it held genl_mutex. A disconnect still running after 2 s closes the kept ends, as without the switch. | |

## Guest memory and the memfd export

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_KERNEL_HAS_UFFD_HASH_FIX` | off | `1` | States that the running kernel carries the hugetlb fault mutex fix 0217c7fb4de4 although its release starts with `6.6.0-132.`, as a rebuilt kernel that keeps the release string does. The orchestrator then skips the release check that keeps the memfd backend and `uffd-minor` off without the `klp_uffd_hash` live patch, and instead keeps them off when that live patch is enabled, since on such a kernel it would hash huge page indexes twice. Checked at start and again before resumes that would share guest memory, at most every 5 s, whatever the start found: a live patch enabled after the start takes effect without a restart, and one replaced or disabled while the orchestrator runs keeps the later resumes on private memory. | |
| `E2B_UFFD_MINOR_MAX_STARTING` | 1 | integer; 0 or less is no limit; a value that is not a number is 1 | A resume fills its pages through minor faults only when at most N resumes, itself included, are in flight; the others copy them into the memfd with `UFFDIO_COPY`. | `uffd-minor` |
| `E2B_MINOR_PREFETCH_MAX` | no bound | positive integer | At most N prefetches across the node write into shared guest memory at once; each clears a huge page and copies it in user space. Demand faults are not bounded. | `uffd-minor` |
| `E2B_UFFD_PREFETCH_COPIERS` | no bound | positive integer | At most N prefetch copy batches run at once across the process, each of at most 16 pages, so that some CPU slots stay free for demand-fault workers. A copy worker waits for a slot parked, before it pins its thread. Demand faults are not bounded. | |
| `E2B_PAGE_COPY_CGO` | off | `1` | Minor-fault page fills copy in C, which the Go scheduler counts as a system call, so a goroutine copying huge pages does not hold up a stop-the-world pause. Only sources a read cannot fault on are copied in C (the shared zero huge page and the current template mirror); the others are copied in Go, where a memory fault becomes an error. | a cgo build; `uffd-minor` |
| `E2B_NUMA_TEMPLATE_MIRROR` | off | `1` | Keeps one copy of the template's memory per NUMA node and fills pages from the copy on the caller's node. One template is mirrored at a time, at the cost of a device-sized buffer per node (2 GiB per node for a 2 GiB template); every failure falls back to the template itself. A mirror is built only while MemAvailable is at least twice its size, and released, with a warning, once MemAvailable falls below its size, checked every 10 s; no mirror is then built for 10 minutes. | |
| `E2B_NUMA_SPREAD_WORKERS` | off | `1` | Gives each sandbox a home NUMA node when it first starts, the nodes taken in turn, and keeps it when the sandbox is resumed. The prefetch at every start and resume takes the pages it copies into guest memory from the home node. While copies for sandboxes at home on other nodes are in progress, the export of its memory at a checkpoint, the upload of its snapshot files to local storage and the prefetch at resume bind their thread to the CPUs of the home node for the copy. The export, upload and harvest a pause leaves running after it returns are never bound, and a copy with no other node busy stays where the scheduler put it. Without it the copies of many sandboxes gather on the node of the thread that woke them and go through one memory controller. | |
| `E2B_MEMFD_COPY_PWRITE` | off | `1` | The memfd export writes the cache file with pwrite instead of through its mapping. | `use-memfd` |
| `E2B_MEMFD_COPY_SPLICE` | off | `1` | The memfd export moves pages into the cache file with vmsplice and splice; a segment that fails is written again with pwrite. | `use-memfd` |
| `E2B_MEMFD_COPY_SPLICE_MAX` | no bound | positive integer | At most N exports splice at once; the others use pwrite. | `E2B_MEMFD_COPY_SPLICE` |
| `E2B_SKIP_UNCHANGED_MAX_BLOCKS` | off | positive integer | At most N blocks are compared at once across the background comparisons of unchanged blocks of all exports, and one export holds at most a quarter of them (2 to 4) at once; many pauses in flight no longer run several hundred comparison goroutines at once. An export that would wait more than 2 s for a slot, or would wait at all while less than a tenth of the huge page pool is free and unreserved, stops comparing and copies the blocks it has not compared: it holds the sandbox's guest memory in the pool until it ends. The synchronous comparison of an in-place snapshot is not bounded. | `memfd-export-skip-unchanged` |

An export uses the populated copy when allowed, then splice, then pwrite when
any of the three switches is on, and otherwise writes through the mapping as the
packaged release does.

## Pause, checkpoint and resume

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_PAUSE_DEFER_FC_EXIT` | off | `1` | A stop sends the signal and leaves the wait for the Firecracker exit and the uffd stop to the background; the cgroup, the network slot and the NBD device are released only after the exit. A slot in an external (CNI) network namespace is still torn down at the stop. If Firecracker never exits, these stay held, as without the switch. This background teardown is not counted in `outstanding_work`, and the shutdown drain does not wait for it. | `E2B_NBD_ASYNC_TEARDOWN`, without which the rootfs close still waits for the exit |
| `E2B_PAUSE_DEFER_FC_EXIT_MIN` | 0 | 0 or more | Defers the exit only when the peak of concurrent pauses, checkpoints included, within the last 3 s is at least N. A stop that does not defer waits for the exit only until N pauses are in flight, and then defers the rest of the wait. | `E2B_PAUSE_DEFER_FC_EXIT` |
| `E2B_PAUSE_DEFER_FC_EXIT_AFTER_MS` | 0 (no bound) | milliseconds | A stop that does not defer waits for the exit at most N ms, and then defers the rest of the wait. A quick exit is still waited for. | `E2B_PAUSE_DEFER_FC_EXIT` |
| `E2B_INHERIT_PREFETCH` | off | `checkpoint`, `pause` or `all` | The snapshots those operations produce start with the startup prefetch list of the source sandbox's template; a list collected later replaces it. | |
| `E2B_CACHE_SKIP_FSYNC` | off | `1`, `async` | Diff files written to the node-local cache are not fsynced; with `async` the fsync runs in the background. These files are only read by the same process. | |
| `E2B_CACHE_META_SKIP_FSYNC` | off | `1` | Snapshot metadata written to the node-local cache, and its directory on an atomic replace, is not fsynced. Safe only while each orchestrator process writes into a directory of its own that is never reused. | |
| `FC_SNAPSHOT_SKIP_FSYNC` | off | `1` | Read by Firecracker: the microVM state file a snapshot writes into the node-local cache is not fsynced. Safe under the same condition as `E2B_CACHE_META_SKIP_FSYNC`, since the state file sits next to the metadata in the directory of one cache entry. See "Environment variables" in `firecracker/fc-source/docs/snapshotting/snapshot-support.md`. | |
| `FC_PREGROW_STACK_KB` | off | KiB, up to 4096 | Read by Firecracker: before a snapshot load maps guest memory, the main thread's stack is grown by this much, so that restoring the devices does not grow it page by page under the write side of the process mmap_lock while the uffd handler's `UFFDIO_COPY` calls hold the read side. See "Environment variables" in `firecracker/fc-source/docs/snapshotting/snapshot-support.md`. | |
| `E2B_FS_STORE_LINK` | off | `1` | The local storage backend stores the memory diff of a snapshot (the `memfile` object) as a hard link to its file in the node-local cache instead of a copy: linked under a temporary name and renamed over the object, so an existing object is replaced, never written through. It takes effect only when the storage directory (`LOCAL_TEMPLATE_STORAGE_BASE_PATH`) and the cache directory are on one file system; otherwise, and on any other failure, the file is copied as before. Relies on nothing writing a cache file once its export has ended. The cache file's data is written back (fsync) in the background 35 s after the link, once the kernel has written most of it back on its own, so that the write-back does not slow the snapshots that follow: the file is first marked with the host's boot ID (xattr `user.e2b.unsynced`), and the mark is removed once its data is on disk. The next start of the orchestrator writes back the objects still marked with its own boot ID and removes those marked with another one, so that a host crash leaves no object rather than one that reads zeros where the data had not reached the disk; it loses the objects linked in the last 35 s or so. Where the file system keeps no user xattrs the data is written back before the link, which holds a snapshot until it is done. A graceful stop does not wait out the 35 s: it writes the waiting objects back at once. The disk-pressure eviction of the cache passes over a diff whose file is linked this way, since deleting it frees no space. | local storage |
| `E2B_FS_STORE_LINK_NO_SYNC` | off | `1` | For benchmarks: the linked `memfile` object is not written back at all, neither after the link nor before it, and gets no mark; its data reaches the disk whenever the kernel writes it back. A host crash can then leave an object that reads zeros where its data had not reached the disk, which the next start cannot detect. Not for production. | `E2B_FS_STORE_LINK` |
| `E2B_HARVEST_MAX_CONCURRENT` | off | positive integer | The prefetch harvest after a pause takes a slot from a semaphore of its own, at most N at once, instead of a starting slot. | `pause-resume-prefetch-harvest` |
| `E2B_HARVEST_RELEASE_BEFORE_REAP` | off | `1` | The harvest gives its slot back once the trace is collected, before its throwaway sandbox is stopped. | `pause-resume-prefetch-harvest` |
| `E2B_HARVEST_FAULT_ONLY` | off | `1` | The throwaway resume of the pause-resume prefetch harvest copies no init trace into guest memory, so its guest faults in every block it touches through envd `/init` and the harvested trace, the next resume's init trace, holds exactly those blocks in first-touch order instead of every block of the previous trace. The last-cycle diff is still fetched for it. Other resumes are unchanged. | `pause-resume-prefetch-harvest` |
| `E2B_CHECKPOINT_EARLY_UPLOAD` | off | `1` | A checkpoint that resumes a new Firecracker uploads the memory and rootfs objects and the snapfile in the background right after the snapshot, while it waits for a starting slot and resumes; the upload step then waits for them and uploads the metadata. The checkpoint still returns only once everything is uploaded. A checkpoint that fails before the upload step can leave partial objects in the storage, as a failed upload does. | an uncompressed V3 upload; `peer-to-peer-async-checkpoint` off |
| `E2B_INPLACE_CHECKPOINT` | off | `1` | A checkpoint pauses the VM, exports its memory synchronously and resumes the same Firecracker, also without `use_sync_wp`, the `in-place-checkpoint` flag and the Firecracker release gate. Each export covers every page written since the template was loaded. Such a checkpoint starts no VM and takes no starting slot. With `E2B_INHERIT_PREFETCH` set to `checkpoint` or `all`, its snapshot starts with the startup prefetch list of the template. | `defer-memory-export` off |
| `E2B_INPLACE_SKIP_UNCHANGED` | off | `1` | The synchronous export of an in-place checkpoint also leaves out the blocks that still match the template, as `memfd-export-skip-unchanged` does for a pause. The guest stays paused for that copy, so fewer blocks shorten its freeze. | `use-memfd`, `memfd-export-skip-unchanged` |
| `E2B_INPLACE_SPLICE_UNBOUNDED` | off | `1` | The synchronous export of an in-place checkpoint splices even when `E2B_MEMFD_COPY_SPLICE_MAX` exports already do; it still counts towards that bound for the others. | `E2B_MEMFD_COPY_SPLICE` |
| `E2B_CHECKPOINT_EXPEDITE_EXPORT` | off | `1` | A checkpoint that resumes a fresh sandbox from its new snapshot moves the background comparison of that snapshot's export from the slots of `E2B_SKIP_UNCHANGED_MAX_BLOCKS` to a pool of its own of the same size, shared by the expedited comparisons, as the resume waits for it; it does not stop comparing. Pauses keep the bound. | `E2B_SKIP_UNCHANGED_MAX_BLOCKS` |

## Tracing

| Variable | Default | Values | Effect |
|---|---|---|---|
| `PERF_TRACE` (packaged) | on | `0`, `false`, `no`, `off` turn it off | Records the phases of each request and logs them as one `[PerfTrace]` line. |
| `PERF_TRACE_VERBOSE` | off | `1` | Also logs a line for every phase as it ends. |

## Feature flags without LaunchDarkly

`E2B_FF_OVERRIDES` sets feature flags by key, as a JSON object, for example
`{"uffd-minor":true}`. It is applied last, after the per-flag `E2B_FF_*`
variables of the packaged release. An unknown key, or a value of the wrong type,
stops the orchestrator at start. The overrides only apply when
`LAUNCH_DARKLY_API_KEY` is not set; otherwise the orchestrator logs that it
ignores them and uses LaunchDarkly.

`E2B_FF_OVERRIDES_FILE` names a file holding such a JSON object that the
orchestrator reads again every 5 s and applies on top of the values set at
start, so that a feature behind a flag can be turned off on a running node,
for example with `{"uffd-minor":false,"use-memfd":false}`. Each change is
logged as a warning (`feature flag set by the overrides file`). A key removed
from the file, or the file removed, gives the flag back the value it had
before (`feature flag no longer set by the overrides file`). A file that does
not parse, or sets an unknown flag or a value of the wrong type, is logged as
an error and changes nothing. Like `E2B_FF_OVERRIDES` it only applies without
`LAUNCH_DARKLY_API_KEY`. A flag change takes effect for the next operation
that reads the flag: sandboxes already running keep what they have.

Flags added or changed in this tree:

| Flag | Default | Effect |
|---|---|---|
| `uffd-minor` | false | Backs huge page guest memory with a memfd, as `use-memfd` does, and has the uffd handler write each page into its own mapping of the memfd and map it with `UFFDIO_CONTINUE` instead of `UFFDIO_COPY`. Needs huge pages and the Firecracker of this tree, which registers such memory for minor faults when the kernel supports it; otherwise the handler copies as before. |
| `memfd-export-skip-unchanged` | false | The memfd export leaves out the dirty blocks equal to the memory the sandbox was resumed from; with `memfd-background-copy` the comparison runs off the pause. Not applied when memfile dedup is on. |
| `max-starting-instances-per-node` | 30 | Starting slots per node when `MAX_STARTING_INSTANCES_PER_NODE` is not set. |

## Set by the orchestrator

Do not set these by hand; the orchestrator passes them to the processes it
starts.

| Variable | Read by | Meaning |
|---|---|---|
| `E2B_FC_MOUNT_PRIVATE` | `fc-netns-exec` | The mount namespace was copied from the private holder, so `mount --make-rprivate /` can be skipped. |
| `E2B_FC_NETNS_FD` | `fc-netns-exec` | The slot's network namespace is inherited as this descriptor. |
| `FC_TAP_FD`, `FC_TAP_OFFLOAD` | Firecracker | The inherited tap queue and the offload flags already set on it (`E2B_TAP_HOLD`). |
| `GOMAXPROCS=1` | `fc-netns-exec` | The helper on the start chain runs with one P. |

## Operations

### Turning a feature off

- A feature behind a flag (`uffd-minor`, `use-memfd`,
  `memfd-export-skip-unchanged`, `pause-resume-prefetch-harvest`,
  `in-place-checkpoint`, `defer-memory-export`, ...) can be turned off on a
  running node: without LaunchDarkly, write it to the file named by
  `E2B_FF_OVERRIDES_FILE`, for example `{"uffd-minor":false,"use-memfd":false}`;
  it applies to the next operation that reads the flag, within 5 s. Sandboxes
  already running keep what they have. This is the first step when the guest
  memory paths misbehave: new resumes go back to private memory and
  `UFFDIO_COPY`.
- An environment switch changes with a restart of the orchestrator. Drain the
  node first: the api places no new sandboxes on a draining node, and its
  Pauses wait for their uploads. Wait until the outstanding work the node reports is 0 (it
  includes the background teardowns and deferred cleanups), then restart; the
  job's `kill_timeout` of 10 minutes covers the uploads still running.
- Turn a switch off together with the switches that need it (the "Needs"
  column): the start check logs `switch misconfigured` for any switch left on
  without one it needs. Groups that go together: the `E2B_FW_*` switches with
  `E2B_FW_PER_OP_CONN` (and `E2B_FW_KEEPER_CLOSE` with `E2B_TAP_HOLD`); the
  `E2B_NBD_SKIP_FLUSHBUF`, `E2B_NBD_DISCONNECT_SHARED_CONN` and
  `E2B_PAUSE_DEFER_FC_EXIT*` switches with `E2B_NBD_ASYNC_TEARDOWN`;
  `E2B_MEMFD_COPY_SPLICE_MAX` and `E2B_INPLACE_SPLICE_UNBOUNDED` with
  `E2B_MEMFD_COPY_SPLICE`; `E2B_CHECKPOINT_EXPEDITE_EXPORT` with
  `E2B_SKIP_UNCHANGED_MAX_BLOCKS`.

### What to watch

| Metric | Tells |
|---|---|
| `orchestrator.fallback{path,reason}` | An optimization fell back to the slower path, for example `fc.spawner`, `fc.start_chain`, `network.tap_hold`, `network.tap_keeper`, `uffd.minor`, `block.skip_unchanged`, `block.memfd_splice`, `storage.fs_link`, `nbd.fail_fast`, `server.checkpoint_slot`. A path that keeps counting runs degraded. |
| `orchestrator.helper.alive{helper}` | The Firecracker spawners (with `of`, how many there should be), the tap keeper and the mount namespace holder that run. Spawners and the keeper are started again after a backoff; the holder is not, and its starts count as `fc.start_chain` `holder_gone` until a restart. |
| `orchestrator.resume.memory_mode{mode,reason}` | Resumes on `memfd-minor`, `memfd-copy` or `private` memory, and why not on `memfd-minor`. |
| `orchestrator.sandbox.start_slots{slot,state}` | Starting, in-flight and harvest slots: used, limit and requests waiting. Waiting that stays above 0 turns creates away after `E2B_START_SLOT_WAIT_MS`. |
| `orchestrator.block.limiter{name,state}` | The comparison slots and the splice bound of the memory export, used and limit. |
| `orchestrator.background.inflight{kind}` | Background teardowns and deferred cleanups not ended. |
| `orchestrator.memfd.export_failed` | Background memory exports that failed: the snapshot of that pause is lost. |
| `orchestrator.config.switch{name,value}` | The switches the node runs with. |

Log lines to know: `switch misconfigured` and `effective switches` at start;
`fc spawner gone, starting it again after a backoff`; `tap keeper exited` and
`tap keeper did not answer, killing it`; `pinned mount namespace holder
exited`; `memory export to the local cache failed`; `the kernel no longer
passes the hugetlb fault mutex check`; `numa template mirror released: the
node is short of memory`; `feature flag set by the overrides file`.

### After a crash or a kill

The next start of the orchestrator cleans up what the previous one left:
it empties the node-local cache directory, so a snapshot whose upload had not
landed is lost (the reason a draining node's Pauses wait for their uploads);
it force-disconnects the NBD devices left connected (`reclaiming orphaned nbd
device`); it takes back or removes the network namespaces left in
`/run/netns`; and with `E2B_FS_STORE_LINK` it writes back the `memfile`
objects linked before their data reached the disk, or removes them if the
host rebooted since (`linked memfile objects checked after a stop`). To check a node by hand after a stop: no `firecracker` process
remains (`pgrep -x firecracker`), no NBD device is connected
(`cat /sys/block/nbd*/pid` finds nothing), and `HugePages_Free` in
`/proc/meminfo` is back to `HugePages_Total` once no sandbox runs.

The node serves again only once this reclaim is done. `startup resource
reclaim completed` gives what it took back and how long each step took
(`took`). On Kunpeng 950, after a SIGKILL with 60 sandboxes, the reclaim took
9 s, most of it the network slots of the whole pool (removed with one
iptables-restore per table, then 16 at a time), and the node was ready 73 s
after the kill: nomad waits about 16 s before it starts the task again, and
the api's gRPC connection to the node reconnects after a backoff that grows
with the time the node was away.

A graceful stop (SIGTERM, as nomad sends it) first drains: the node reports
ShuttingDown, so the api places no new sandbox on it, and waits for the live
ones to end by themselves; it does not stop them. A node with sandboxes running therefore waits until the job's
`kill_timeout` and is then killed together with them (10 minutes in the
benchmark job). Before restarting a node, pause or delete its sandboxes; the
drain then ends within seconds and the restart took about a minute.

## Benchmark configuration

The Kunpeng 950 benchmarks of this tree ran the orchestrator with the following
set, on top of the job's other settings, with `E2B_FC_NETNS_EXEC_HELPER` and
`FIRECRACKER_VERSIONS_DIR` pointing at the build under test. `GOMAXPROCS` and
`GOGC` are Go runtime settings rather than switches: without the first the
runtime schedules for every host CPU, and the second makes garbage collections
less frequent. The pool sizes of the packaged release let a batch of 500 creates
take prepared NBD devices and network slots.

```
MAX_STARTING_INSTANCES_PER_NODE=64
MAX_STARTING_INSTANCES_SCOPE=vm
E2B_MAX_INFLIGHT_CREATES=512
GOMAXPROCS=64
GOGC=400
SOCKET_WAIT_MODE=inotify
NBD_POOL_SIZE=600
NETWORK_POOL_NEW_SLOTS_SIZE=800
NETWORK_POOL_REUSED_SLOTS_SIZE=800
E2B_FF_OVERRIDES={"uffd-minor":true}
E2B_FC_DIRECT_HELPER=1
E2B_FC_SLIM_MOUNT_NS=1
E2B_SLOT_DISABLE_IPV6=1
E2B_VETH_SINGLE_QUEUE=1
E2B_NETWORK_POOL_QUIET_MS=3000
E2B_TAP_HOLD=1
E2B_FW_PER_OP_CONN=1
E2B_FW_ASYNC_CLOSE=1
E2B_FW_KEEPER_CLOSE=1
E2B_NBD_ASYNC_TEARDOWN=1
E2B_NBD_CONNECT_OWN_CONN=1
E2B_NBD_DISCONNECT_SHARED_CONN=1
E2B_NBD_SKIP_FLUSHBUF=1
E2B_UFFD_MINOR_MAX_STARTING=1000
E2B_MINOR_PREFETCH_MAX=16
E2B_PAGE_COPY_CGO=1
E2B_NUMA_TEMPLATE_MIRROR=1
E2B_MEMFD_COPY_PWRITE=1
E2B_MEMFD_COPY_SPLICE=1
E2B_MEMFD_COPY_SPLICE_MAX=10
E2B_PAUSE_DEFER_FC_EXIT=1
E2B_PAUSE_DEFER_FC_EXIT_MIN=16
E2B_SNAPSHOT_SLOT_SCOPE_VM=1
E2B_CHECKPOINT_SLOT_AT_RESUME=1
E2B_INHERIT_PREFETCH=all
E2B_CACHE_SKIP_FSYNC=1
E2B_HARVEST_MAX_CONCURRENT=32
E2B_HARVEST_DENIED_SLOTS=1
E2B_HARVEST_RELEASE_BEFORE_REAP=1
E2B_THROWAWAY_SLOT_RETURN_NOW=1
```

A production node differs from this set in two start limits. `E2B_MAX_INFLIGHT_CREATES=512` is above
any burst the benchmarks drove, so it does not bound the envd wait at all; set it to the in-flight
count the node was measured to hold, 128 to 192 on Kunpeng 950, so that an overload is refused and
placed elsewhere instead of timing out in envd in batches. Set `E2B_START_SLOT_WAIT_MS` to 10000 to
20000, so that a saturated node turns creates away while the api still has time to place them on
another node.

The last four have no effect in this set, since it does not turn on
`pause-resume-prefetch-harvest`. The pause and resume combinations of the
snapshot benchmarks add flags to `E2B_FF_OVERRIDES`, for example
`{"defer-rootfs-export":true,"use-memfd":true,"memfd-background-copy":true,"memfd-export-skip-unchanged":true,"uffd-minor":true}`.
