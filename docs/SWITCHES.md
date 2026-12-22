# Environment switches

This page lists the environment variables that this tree adds on top of the
packaged 2026.30 release (src-openeuler/e2b-infra), read by the orchestrator, its
`vmm-netns-exec` helper and Firecracker, together with a few variables of the
packaged release whose handling changed or that the new ones depend on (marked
"packaged").

The orchestrator reads them from its own environment, the `env` block of the
Nomad job or the container environment, and most of them once at start; change
them with a restart. `vmm-netns-exec` and Firecracker inherit the orchestrator's
environment.

Where the code is: what this tree changes in a package of the packaged release
is in the files it changes, and a new feature is in a file of its own in that
package (such as `fc/spawner.go`, `block/numa_mirror.go` or
`network/tap_keeper.go`). `packages/shared/pkg/numaspread` is a new package.
Firecracker is not changed in this tree: the prebuilt binary
`firecracker/fc-versions/v1.14.4_optimized/arm64/firecracker` carries the Firecracker
changes; a node selects it with `DEFAULT_FIRECRACKER_VERSION=v1.14.4_optimized` and
the `firecracker-versions` flag set to `{"v1.14":"v1.14.4_optimized"}`.

Unless a row says otherwise:

- An on/off switch is on when set to `true` and off when set to `false`. `1`/`0`,
  `yes`/`no` and `on`/`off` are taken too, in any case and with surrounding
  spaces ignored. Any other value leaves it off; so does none, or an empty one.
- `E2B_VMM_SPAWNER`, `E2B_VMM_SETPGID`, `E2B_VMM_EXIT_NETPOLL`, `E2B_VMM_DIRECT_HELPER`,
  `E2B_VMM_SLIM_MOUNT_NS` and `E2B_VMM_PREPARE_VM` were named `E2B_FC_...`
  before the start chain was shared with StratoVirt. The former name is still
  read while the new one is unset or empty, and the start check logs a warning
  `switches set under their former name` asking to rename it.
  `E2B_PAUSE_DEFER_VMM_EXIT` was likewise named `E2B_PAUSE_DEFER_FC_EXIT`.
- A number that does not parse, or is out of the range given, is read as the
  default.
- The default is the behaviour of the packaged release. Every new switch is off
  by default.

The "Needs" column names what a switch has no effect without.

At start the orchestrator checks its environment against the switches of this
page. It logs an error `switch misconfigured` for each value a switch does not
take (such as `E2B_PAUSE_DEFER_VMM_EXIT=ture`, which leaves it off) and for each switch that
is on without one it needs, a warning naming the `E2B_` variables that are no
switch (a misspelled name), and one line `effective switches` with every
switch set. An empty value counts as unset, as deployment templates render a
variable left out of `.env` empty.

## Start limits

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `MAX_STARTING_INSTANCES_PER_NODE` (packaged) | the flag `max-starting-instances-per-node`, 30 | positive integer | Sandbox starts that may run at once on the node (creates from a template, resumes from a snapshot, checkpoints); the others wait up to the acquire timeout and then fail with ResourceExhausted. A positive value overrides the flag, which is then no longer refreshed. A value that does not parse is logged as an error and the flag is used; 0 or a negative value makes the orchestrator fail at start. | |
| `MAX_STARTING_INSTANCES_SCOPE` | `create` | `create`, `vm`; any other value is `create` | How much of a create from a template holds its starting slot: the whole create, or from the start until the VM runs, leaving the envd wait outside. `vm` also turns on two more things (`server/restore_slot.go`). At most 512 creates and resumes are in flight on the node, counted from before the starting slot until Create returns, which bounds the envd wait once the starting slot is given back early; a create waits for this slot before the starting slot, and holds no starting slot meanwhile. And a checkpoint that resumes a new Firecracker takes its starting slot, and counts as in flight, only from right before that resume instead of from the beginning, so its pause half holds none; an in-place checkpoint never counts. It still waits, at most 10 s, for a free slot before the pause, giving it back at once, so a full node refuses it with ResourceExhausted while the sandbox is untouched. After the snapshot the resume waits at most 60 s for its slots and then goes ahead without them, since failing there would lose the sandbox. | |
| `E2B_SNAPSHOT_SLOT_SCOPE_VM` | off | `true` | A resume from a snapshot and a checkpoint hold their starting slot only until the VM runs, as `MAX_STARTING_INSTANCES_SCOPE=vm` does for creates from a template. | |

## Start chain

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_VMM_NETNS_EXEC_HELPER` (packaged) | `/opt/e2b-infra/bin/vmm-netns-exec` | path | The `vmm-netns-exec` binary. Each feature of the helper is probed at start; when a probe fails, the start chain keeps the older steps for that feature, down to `ip netns exec` when the helper is missing. Use the helper built from the same tree as the orchestrator. | |
| `E2B_VMM_PREPARE_VM` (packaged) | on | `0`, `false`, `no`, `off` turn it off | `vmm-netns-exec --prepare-vm` makes the mounts, directories and links of a start with system calls instead of five tool processes. | |
| `E2B_VMM_DIRECT_HELPER` | off | `true` | Two things. A resume starts `vmm-netns-exec` directly; the helper enters the pinned mount namespace and copies a private one itself, saving the `nsenter` and `unshare` execs. Firecracker still runs in its own mount namespace and the slot's network namespace. And the waits for the Firecracker and uffd socket files watch their directory instead of polling every 10 ms (`socket/socket.go`), falling back to polling when inotify cannot be used. | `E2B_VMM_PREPARE_VM` on, for the direct start |
| `E2B_VMM_SLIM_MOUNT_NS` | off | `true` | The holder of the pinned mount namespace also unmounts the system mounts Firecracker never uses, each start copies it without making it private again, and the helper skips `mount --make-rprivate /`. Each of those steps walks the mount table under the global `namespace_sem`. Without it the holder only unmounts `/run/netns`. It also has the slot firewall open its netlink socket for each operation instead of keeping one per slot (`network/firewall.go`), so an idle pooled slot holds no descriptor in the orchestrator (about 800 with a full pool, copied by every fork). | |
| `E2B_VMM_EXIT_NETPOLL` | off | `true` | The goroutine that waits for the VMM to exit parks on a non-blocking pidfd in the Go runtime's network poller and reaps the process only after it has exited, instead of sitting in a blocking `waitid` for the whole life of the VM. A goroutine in a blocking system call keeps its P until sysmon takes it back, which waits up to 10 ms while another P is idle or a thread spins; at 100 concurrent resumes these waits held about a third of the Ps at the start of a batch. When the pidfd cannot be opened non-blocking or polled, the wait blocks as without the switch. | |
| `SOCKET_WAIT_TIMEOUT_SECONDS` (packaged) | 300 | positive integer | Upper bound of each socket wait, independent of the caller's deadline; an explicit cancellation still ends the wait. A value that does not parse, or is 0 or less, is read as 300 and logged once as a warning. | |
| `E2B_VMM_SPAWNER` | off | 1 to 16 | Starts VMM processes from N small spawner processes, the orchestrator binary run again with only its control socket, which take the starts in turn instead of the orchestrator forking itself. A spawner forks with `CLONE_PARENT`, so the VMM is still a child of the orchestrator; fewer forks share one descriptor table. A start that cannot reach a spawner falls back to the plain start. | |
| `E2B_VMM_SETPGID` | off | `true` | Starts the VMM (Firecracker or StratoVirt) in a process group of its own instead of a session of its own, unless the orchestrator has a controlling terminal, or `kernel.sched_autogroup_enabled` is 1 and the orchestrator is in the root cpu cgroup (there the kernel schedules each session as a group, so every VM keeps its own session and its own share of the CPU). `setsid()` also builds a scheduler autogroup, whatever `kernel.sched_autogroup_enabled` says, by walking the runqueue of every possible CPU: 0.6 to 1 ms per start with 384 CPUs, on the path of every create and resume. Without a terminal the session adds nothing: the VMM still leads a group whose id is its pid, which the startup reclaim kills by group, and signals to the orchestrator's group do not reach it. | |

## Network slots and firewall

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_SLOT_DISABLE_IPV6` | off | `true` | Two things. It turns IPv6 off in each slot's network namespace and on the host end of its veth, so slot interfaces add no link-local addresses and neighbour entries; attaching a tap scans the host-wide neighbour table under rtnl. Without it, raise the IPv6 `gc_thresh1` to `gc_thresh3` together with the IPv4 ones. And it keeps one copy of the template's memory per NUMA node and fills pages from the copy on the caller's node (`block/numa_mirror.go`). One template is mirrored at a time, at the cost of a device-sized buffer per node (2 GiB per node for a 2 GiB template); every failure falls back to the template itself. A mirror is built only while MemAvailable is at least twice its size, and released, with a warning, once MemAvailable falls below its size, checked every 10 s; no mirror is then built for 10 minutes. | |
| `E2B_FW_KEEPER_CLOSE` | off | `true` | Lasting firewall sockets are passed to the tap keeper, which closes them 1 s later, so a Firecracker forked in the meantime never runs the release; creating and deleting the slot table take the same route. | `E2B_VMM_SLIM_MOUNT_NS`, `E2B_PAUSE_DEFER_VMM_EXIT` |
| `E2B_FW_STICKY_CONN` | off | `true` | Three things, all in `network/firewall.go`. Each slot firewall keeps one lasting socket, opened in the slot namespace by its first rule change, and commits every later rule change and the table delete through it. It is closed after the table delete, and when the pool hands the slot to a tenant without rules. A slot's next commit then no longer lands in the release of the previous operation's socket. Before its next commit, a slot firewall waits in user space until the release of the last socket it left to a background close or to the tap keeper has returned, instead of queueing in the kernel behind it with the global `nfnl_lock` held (the close gate). The wait ends with the operation's context, and after 10 s in any case, logged as a warning. And a deny-egress throwaway of the prefetch harvest empties the conntrack table of its slot namespace through the sticky socket instead of a netfilter socket of its own, whose release a Firecracker start forked meanwhile could otherwise run, waiting for an RCU grace period under the namespace's `commit_mutex`. When that request fails, the sticky socket is released and the flush goes through its own socket as before. | `E2B_VMM_SLIM_MOUNT_NS` |
| `E2B_THROWAWAY_SLOT_RETURN_NOW` | off | `true` | The slot of a harvest throwaway returns to the pool as soon as its Firecracker has exited, instead of after `ReturnDelay`; a throwaway is not routed, so there is nothing to drain. | `pause-resume-prefetch-harvest` |

## NBD rootfs

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_NBD_ASYNC_TEARDOWN` | off | `true` | The rootfs close waits only for the writeback and the server stop; the NBD disconnect and the device return move to the background, each disconnect on a genetlink connection of its own. | |
| `E2B_NBD_WRITE_BUF_POOL` | off | `true` | Reuses the payload buffers of NBD write requests (power-of-two classes from 4 KiB to 1 MiB, at most 64 MiB idle per class) and pre-faults the socket read buffer of each dispatcher, so the copy from the NBD socket no longer faults fresh heap pages inside the kernel, which takes the process-wide mmap_lock. Larger requests are allocated as before. | |
| `E2B_NBD_FAIL_FAST` | off | `true` | Disconnects an NBD device as soon as every handler serving its connections has stopped on its own, for instance after the kernel gave a connection up on a "Double reply on req". With one connection per device no command can be answered any more and each one fails with EIO after the 90 s I/O timeout, which a sync of the device, such as the rootfs close of a removed sandbox, waits out while holding the device and its pool slot; the disconnect fails them at once with the same error. Does nothing once the mount has started its own teardown. | |
| `E2B_NBD_QUIET_DISCONNECT` | off | `true` | When an NBD device is quiesced, stops its handlers with a read deadline instead of closing the server end of each socket pair, and closes that end only after the kernel has been asked to disconnect the device. Closed first, every device released logs two error lines ("Receive control failed (result -32)", "Send disconnect failed -32"); at the default console log level they are written to the console synchronously by the next thread that calls printk, and on Kunpeng 950 a batch of 100 pauses kept an nbd netlink call writing the serial console for about a second while it held genl_mutex. A disconnect still running after 2 s closes the kept ends, as without the switch. | |

## Guest memory and the memfd export

The flags `use-memfd` and `uffd-minor` need the Firecracker binary
`v1.14.4_optimized` and a kernel that carries the hugetlb fault mutex fix
0217c7fb4de4. The 6.6.0-132.* kernels of openEuler 24.03 SP3 lack it; there they
need the `klp_uffd_hash` live patch, enabled and past its transition, before the
flags are turned on. The orchestrator does not check the kernel: without the
fix, a `UFFDIO_COPY` or `UFFDIO_CONTINUE` and a page fault on the same huge page
take different mutexes, which can hang vCPUs for good under load.

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_UFFD_MINOR_MAX_STARTING` | 1 | integer; 0 or less is no limit; a value that is not a number is 1 | A resume fills its pages through minor faults only when at most N resumes, itself included, are in flight; the others copy them into the memfd with `UFFDIO_COPY`. | `uffd-minor` |
| `E2B_UFFD_PREFETCH_COPIERS` | no bound | positive integer | At most N prefetch copy batches run at once across the process, each of at most 16 pages, so that some CPU slots stay free for demand-fault workers. A copy worker waits for a slot parked, before it pins its thread. Demand faults are not bounded. | |
| `E2B_NUMA_SPREAD_WORKERS` | off | `true` | Gives each sandbox a home NUMA node when it first starts, the nodes taken in turn, and keeps it when the sandbox is resumed. The prefetch at every start and resume takes the pages it copies into guest memory from the home node. While copies for sandboxes at home on other nodes are in progress, the export of its memory at a checkpoint, the upload of its snapshot files to local storage and the prefetch at resume bind their thread to the CPUs of the home node for the copy. The export, upload and harvest a pause leaves running after it returns are never bound, and a copy with no other node busy stays where the scheduler put it. Without it the copies of many sandboxes gather on the node of the thread that woke them and go through one memory controller. | |
| `E2B_MEMFD_COPY_PWRITE` | off | `true` | Two things. The memfd export writes the cache file with pwrite instead of through its mapping (`block/memfd.go`). And diff files written to the node-local cache are not fsynced (`build/local_diff.go`); these files are only read by the same process. | `use-memfd`, for the pwrite |
| `E2B_SKIP_UNCHANGED_MAX_BLOCKS` | off | positive integer | At most N blocks are compared at once across the background comparisons of unchanged blocks of all exports, and one export holds at most a quarter of them (2 to 4) at once; many pauses in flight no longer run several hundred comparison goroutines at once. An export that would wait more than 2 s for a slot, or would wait at all while less than a tenth of the huge page pool is free and unreserved, stops comparing and copies the blocks it has not compared: it holds the sandbox's guest memory in the pool until it ends. The synchronous comparison of an in-place snapshot is not bounded. | `memfd-export-skip-unchanged` |

## Pause, checkpoint and resume

| Variable | Default | Values | Effect | Needs |
|---|---|---|---|---|
| `E2B_PAUSE_DEFER_VMM_EXIT` | off | `true` | Three things. A stop sends the signal and leaves the wait for the VMM exit and the uffd stop to the background (`sandbox/cleanup.go`); the cgroup, the network slot and the NBD device are released only after the exit. A slot in an external (CNI) network namespace is still torn down at the stop. If the VMM never exits, these stay held, as without the switch. This background teardown is counted in `outstanding_work` (`orchestrator.background.inflight{kind=deferred_cleanup}`), but the shutdown drain does not wait for it. One long-running `vmm-netns-exec --tap-keeper` process per node holds the tap queue of every slot, outside the orchestrator's descriptor table (`network/tap_keeper.go`). A VMM restored from a snapshot gets a copy of its slot's queue (`FC_TAP_FD` for Firecracker; `-netdev tap,id=netdev,fd=4` for StratoVirt) instead of opening the tap by name, so neither the restore nor the exit takes rtnl for the tap. A Firecracker binary that does not read `FC_TAP_FD` is detected and opens the tap by name. And the rootfs close only fsyncs, without `BLKFLSBUF`, which drains the LRU caches on every CPU (`nbd/path_direct.go`); the background disconnect drops the device cache before the device goes back to the pool. | `E2B_NBD_ASYNC_TEARDOWN`, without which the rootfs close still waits for the exit and still drops the cache with `BLKFLSBUF`; a helper with `--tap-keeper` for the tap queues |
| `E2B_INHERIT_PREFETCH` | off | `checkpoint`, `pause` or `all` | The snapshots those operations produce start with the startup prefetch list of the source sandbox's template; a list collected later replaces it. | |
| `E2B_CACHE_META_SKIP_FSYNC` | off | `true` | Two things. Snapshot metadata written to the node-local cache, and its directory on an atomic replace, is not fsynced (`template/metadata`). And the orchestrator sets `FC_SNAPSHOT_SKIP_FSYNC=1` in its environment at start, which every Firecracker it starts inherits, so the microVM state file a snapshot writes next to the metadata, in the directory of the same cache entry, is not fsynced either. Safe only while each orchestrator process writes into a directory of its own that is never reused. | |
| `FC_PREGROW_STACK_KB` | off | KiB, up to 4096 | Read by Firecracker: before a snapshot load maps guest memory, the main thread's stack is grown by this much, so that restoring the devices does not grow it page by page under the write side of the process mmap_lock while the uffd handler's `UFFDIO_COPY` calls hold the read side. | |
| `E2B_FS_STORE_LINK` | off | `true` | The local storage backend stores the memory diff of a snapshot (the `memfile` object) as a hard link to its file in the node-local cache instead of a copy: linked under a temporary name and renamed over the object, so an existing object is replaced, never written through. It takes effect only when the storage directory (`LOCAL_TEMPLATE_STORAGE_BASE_PATH`) and the cache directory are on one file system; otherwise, and on any other failure, the file is copied as before. Relies on nothing writing a cache file once its export has ended. The cache file's data is written back (fsync) in the background 5 s after the kernel's own write-back age (`vm.dirty_expire_centisecs`, read at start; 35 s with the default 30 s) has passed since the link, once the kernel has written most of it back on its own, so that the write-back does not slow the snapshots that follow: the file is first marked with the host's boot ID (xattr `user.e2b.unsynced`), and the mark is removed once its data is on disk. The next start of the orchestrator writes back the objects still marked with its own boot ID and removes those marked with another one, so that a host crash leaves no object rather than one that reads zeros where the data had not reached the disk; it loses the objects linked within that delay. Where the file system keeps no user xattrs the data is written back before the link, which holds a snapshot until it is done. A graceful stop does not wait out the delay: it writes the waiting objects back at once. The disk-pressure eviction of the cache passes over a diff whose file is linked this way, since deleting it frees no space. | local storage |
| `E2B_HARVEST_FAULT_ONLY` | off | `true` | The throwaway resume of the pause-resume prefetch harvest copies no init trace into guest memory, so its guest faults in every block it touches through envd `/init` and the harvested trace, the next resume's init trace, holds exactly those blocks in first-touch order instead of every block of the previous trace. The last-cycle diff is still fetched for it. Other resumes are unchanged. | `pause-resume-prefetch-harvest` |
| `E2B_INPLACE_CHECKPOINT` | off | `true` | A checkpoint pauses the VM, exports its memory synchronously and resumes the same Firecracker, also without `use_sync_wp`, the `in-place-checkpoint` flag and the Firecracker release gate. Each export covers every page written since the template was loaded. Such a checkpoint starts no VM and takes no starting slot. With `E2B_INHERIT_PREFETCH` set to `checkpoint` or `all`, its snapshot starts with the startup prefetch list of the template (`server/sandboxes.go`). The switch also has the synchronous export of an in-place checkpoint leave out the blocks that still match the template, as `memfd-export-skip-unchanged` does for a pause (`sandbox/sandbox.go`). The guest stays paused for that copy, so fewer blocks shorten its freeze. | `defer-memory-export` off; `use-memfd` and `memfd-export-skip-unchanged` for the skip |
| `E2B_CHECKPOINT_EXPEDITE_EXPORT` | off | `true` | A checkpoint that resumes a fresh sandbox from its new snapshot moves the background comparison of that snapshot's export from the slots of `E2B_SKIP_UNCHANGED_MAX_BLOCKS` to a pool of its own of the same size, shared by the expedited comparisons, as the resume waits for it; it does not stop comparing. Pauses keep the bound. | `E2B_SKIP_UNCHANGED_MAX_BLOCKS` |

## Feature flags without LaunchDarkly

`E2B_FF_OVERRIDES` sets feature flags by key, as a JSON object, for example
`{"uffd-minor":true}`. It is applied last, after the per-flag `E2B_FF_*`
variables of the packaged release. An unknown key, or a value of the wrong type,
stops the orchestrator at start. The overrides only apply when
`LAUNCH_DARKLY_API_KEY` is not set; otherwise the orchestrator logs that it
ignores them and uses LaunchDarkly.

Flags added or changed in this tree:

| Flag | Default | Effect |
|---|---|---|
| `uffd-minor` | false | Backs huge page guest memory with a memfd, as `use-memfd` does, and has the uffd handler write each page into its own mapping of the memfd and map it with `UFFDIO_CONTINUE` instead of `UFFDIO_COPY`. Needs huge pages and the Firecracker of this tree, which registers such memory for minor faults when the kernel supports it; otherwise the handler copies as before. |
| `memfd-export-skip-unchanged` | false | The memfd export leaves out the dirty blocks equal to the memory the sandbox was resumed from; with `memfd-background-copy` the comparison runs off the pause. Not applied when memfile dedup is on. |
| `build-kernel-cmdline-args` | `E2B_BUILD_KERNEL_CMDLINE_ARGS`, else empty | Extra guest kernel command line parameters for the templates built from then on, such as `initcall_blacklist=wg_mod_init`. Without LaunchDarkly and without an `E2B_FF_OVERRIDES` entry, the template manager takes them from `E2B_BUILD_KERNEL_CMDLINE_ARGS` in its environment, read at start: set it in `.env` and restart the template manager. A parameter the orchestrator reserves (`init`, `console`, `root`, ...) makes it ignore the whole value. |

## Set by the orchestrator

Do not set these by hand; the orchestrator passes them to the processes it
starts.

| Variable | Read by | Meaning |
|---|---|---|
| `E2B_VMM_MOUNT_PRIVATE` | `vmm-netns-exec` | The mount namespace was copied from the private holder, so `mount --make-rprivate /` can be skipped. |
| `E2B_VMM_NETNS_FD` | `vmm-netns-exec` | The slot's network namespace is inherited as this descriptor. |
| `FC_SNAPSHOT_SKIP_FSYNC` | Firecracker | `1` with `E2B_CACHE_META_SKIP_FSYNC` on, unset otherwise: a snapshot does not fsync the microVM state file. |
| `FC_TAP_FD`, `FC_TAP_OFFLOAD` | Firecracker | The inherited tap queue and the offload flags already set on it (`E2B_PAUSE_DEFER_VMM_EXIT`). |
| `GOMAXPROCS=1` | `vmm-netns-exec` | The helper on the start chain runs with one P. |

## Operations

### Turning a feature off

- A feature behind a flag (`uffd-minor`, `use-memfd`,
  `memfd-export-skip-unchanged`, `pause-resume-prefetch-harvest`,
  `in-place-checkpoint`, `defer-memory-export`, ...) is turned off, without
  LaunchDarkly, in `E2B_FF_OVERRIDES`, for example
  `{"uffd-minor":false,"use-memfd":false}`, with a restart as for a switch.
  This is the first step when the guest memory paths misbehave: new resumes go
  back to private memory and `UFFDIO_COPY`.
- An environment switch changes with a restart of the orchestrator. Drain the
  node first: the api places no new sandboxes on a draining node, and its
  Pauses wait for their uploads. Wait until the outstanding work the node reports is 0 (it
  includes the background teardowns and deferred cleanups), then restart; the
  job's `kill_timeout` of 3 minutes bounds the uploads still running.
- Turn a switch off together with the switches that need it (the "Needs"
  column): the start check logs `switch misconfigured` for any switch left on
  without one it needs.

### What to watch

| Metric | Tells |
|---|---|
| `orchestrator.fallback{path,reason}` | An optimization fell back to the slower path, for example `vmm.spawner`, `fc.start_chain`, `network.tap_hold`, `network.tap_keeper`, `uffd.minor`, `block.skip_unchanged`, `storage.fs_link`, `nbd.fail_fast`, `server.checkpoint_slot`. A path that keeps counting runs degraded. |
| `orchestrator.helper.alive{helper}` | The VMM spawners (with `of`, how many there should be), the tap keeper and the mount namespace holder that run. Spawners and the keeper are started again after a backoff; the holder is not, and its starts count as `fc.start_chain` `holder_gone` until a restart. Spawners and the keeper write to the orchestrator's log (`component` `vmm-spawner`, `tap-keeper`, through `pkg/childlog`), not to its stdout and stderr, and the shutdown stops them, waiting up to 2 s before it kills them: none outlives the orchestrator on the task's log FIFO, which nomad's logmon would otherwise stop reading after a restart. |
| `orchestrator.resume.memory_mode{mode,reason}` | Resumes on `memfd-minor`, `memfd-copy` or `private` memory, and why not on `memfd-minor`. |
| `orchestrator.background.inflight{kind}` | Background teardowns and deferred cleanups not ended. |
| `orchestrator.memfd.export_failed` | Background memory exports that failed: the snapshot of that pause is lost. |

Log lines to know: `switch misconfigured` and `effective switches` at start;
`vmm spawner gone, starting it again after a backoff`; `tap keeper exited` and
`tap keeper did not answer, killing it`; `pinned mount namespace holder
exited`; `memory export to the local cache failed`; `numa template mirror
released: the node is short of memory`.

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
reclaim completed` gives what it took back. On Kunpeng 950, after a SIGKILL with 60 sandboxes, the reclaim took
9 s, most of it the network slots of the whole pool (removed with one
iptables-restore per table, then 16 at a time), and the node was ready 73 s
after the kill: nomad waits about 16 s before it starts the task again, and
the api's gRPC connection to the node reconnects after a backoff that grows
with the time the node was away.

A graceful stop (SIGTERM, as nomad sends it) first drains: the node reports
ShuttingDown, so the api places no new sandbox on it, and waits for the live
ones to end by themselves; it does not stop them. A node with sandboxes running therefore waits until the job's
`kill_timeout` and is then killed together with them (3 minutes in the
packaged job). Before restarting a node, pause or delete its sandboxes; the
drain then ends within seconds and the restart took about a minute.
