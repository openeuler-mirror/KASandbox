# 增量快照迁移到 Firecracker 1.14.4

## 源码基线

本目录从原 1.12.1 升级到当前部署所使用的 1.14.4 源码系列，再移植本仓库的增量快照和原地回滚修改。

- 源码：[e2b-dev/firecracker](https://github.com/e2b-dev/firecracker)，分支 `firecracker-v1.14-direct-mem`。
- 固定 tip：`621718e6fd6ec4f319c76ae8f61c85df7342f903`。
- 包含上游 1.14.4 release：`97e119947a728c2712fa6c0fe22fe5062f7447f4`。
- 为与当前 openEuler 6.6 部署一致，回退 `621718e6`、`431f1fc7`、`bd85e437`、`9b2c7b59`、`e9febb1f`、`92eacbd3` 的 memfd、UFFD WP/WP_ASYNC、pagemap dirty 功能；UFFD MISSING 保留。其中 memfd 部分（`431f1fc7`、`bd85e437`、`9b2c7b59`）不依赖写保护，后续补丁已恢复，默认不启用。
- 这不是私有 `e2b-dev/e2b-firecracker` 的 `v1.14-0.2.0` 制品。原部署来源记录在本机 `/home/tzf/tmp/e2b-infra/patch/CLASSIFICATION.md`。
- 移植的仓库提交：`f40e5fe2`（HDBSS/dirty ledger/FCDB）、`38bb8b0f`（rollback）、`b8e85c3`（openEuler 兼容）；`b7aef75` 的 iovec 容量修复已由新版包含。
- Rust 固定为 `1.89.0`。保留仓库的构建、上传脚本。

## 接口与格式

- `PUT /snapshot/create`：可选 `dirty_bitmap_path`，必须同时指定 `mem_file_path`。
- `PUT /snapshot/save-dirty-bitmap`：`{"path":"/path/live.fcdb"}`，保存当前 dirty epoch，要求 VM 已暂停。
- `PUT /snapshot/rollback`：`snapshot_path`、`mem_file_path`、可选 `revert_bitmap_path`、`resume_vm`（默认 false），返回恢复页数、字节数和分阶段耗时。
- `GET /`：`dirty_tracking` 返回 `hdbss`、`kvm-wp` 或 `off`。
- `GET /memory/dirty`：恢复原有 OC direct-mem 快照所需的 `{"bitmap":[u64,...]}` 响应，仅允许暂停后查询。按配置的 guest page size（含 2 MiB 大页）聚合宿主页位图，并按 `/memory/mappings` 顺序紧密排列。返回相对本次 boot/load 模板的累计集合，查询不消费 checkpoint 的本轮位图；成功的 Full/Diff 捕获及原地回滚清本轮位图前，将变化保存在独立的运行时累计位图中。关闭跟踪时保守返回所有已插入页，确保完整导出，不依赖 openEuler 不支持的 pagemap WP_ASYNC。无论是否开启跟踪、使用匿名内存还是 memfd，都不返回没有实际内存的页。从未装入的页，内容与加载时的快照一致，不需要导出；加载后又被丢弃的页（balloon、内存热插拔），内容为全 0，由缺页处理程序根据 `UFFD_EVENT_REMOVE` 记录，编排器导出时记为全零页。匿名内存关闭跟踪时，返回这些页会让每次导出都写出整个内存；memfd 则直接读不会触发缺页，读出为全 0，导出的快照会损坏。开启跟踪时也可能遇到，网卡收包缓冲在写入之前就会被标脏。

VM state 继续使用 **8.0.0**，不改变 1.14.4 的序列化字段顺序；保留 6.0.0/4.0.0 转换读取路径。已经完整反序列化当前部署模板的 8.0.0 状态文件。

FCDB v1 全部使用小端编码：`FCDB`（4 字节）、version（u32=1）、host page size（u64）、page count（u64）、bitmap words（u64 数组）。头部 24 字节，bit i 对应内存文件按 region 紧密排列后的第 i 页。

回滚集是运行期间 KVM/userspace 脏页与调用方累计 bitmap 的并集。每次成功写入 Diff 后 dirty epoch 会清空，因此跨多个 epoch 回滚必须由调用方累计此前各层的 bitmap。`mem_file_path` 必须是目标时刻的完整内存视图，不能直接传稀疏 Diff 文件。关闭 dirty tracking 时回滚强制恢复所有页。

## 迁移中的行为修复

- 适配 1.14 的 MMIO/ACPI/PCI device manager 和多 KVM memory slot；每个 destructive dirty-log read 立即进入 userspace ledger。内存和 sidecar 都同步成功才清 ledger，失败可重试。
- 网络回滚复用已分配 iovec 并清除旧时间线的 RX descriptor 缓存，避免运行期 `memfd_create` 被 seccomp 拦截；恢复 transport interrupt status 和 event-index suppression。
- ARM 原地恢复复用 steal-time 注册，避免 `EEXIST`；先 RESET ITS，再恢复寄存器和表，避免已启动 Linux 的 ITS 返回 `EBUSY`。
- 自动恢复后，API adapter 根据 VM 实际运行状态退出暂停循环，使 TAP/virtqueue 事件恢复处理；覆盖 `resume_vm=true` 回滚路径。
- 恢复 ARM 内存后临时切换宿主映射权限，借助 MMU notifier 使 KVM 缓存的地址转换失效。原来的 vCPU reset 在 stage-2 FWB 主机上不保证清除旧的组合 TLB；关闭脏页跟踪时可复现多轮回滚后 tmpfs 内容错误或服务失联，开启跟踪时写保护可能掩盖此问题。映射权限切换保留 UFFD 注册，但会增加后续 stage-2 映射重建成本。
- 清 dirty 基线后更新 VMGenID，确保新 ID 会被下一层增量捕获。
- 增补 release seccomp 恢复 ioctl 和 GNU runtime syscall；openEuler `resize_fdtable` workaround 仅在 `FC_RESIZE_FDTABLE=1` 时启用。

## 验证与边界

2026-11-10，ARM64/openEuler 6.6、Rust 1.89.0：

| 验证 | 结果 |
| --- | --- |
| GNU、musl release 构建，默认 seccomp | 通过 |
| workspace/all-targets `cargo check`、格式、diff 空白检查 | 通过 |
| 内存单元测试 | 18/18 |
| Firecracker API 单元测试 | 75/75 |
| checkpoint 回归（含实际 KVM、失败重试、格式校验） | 4/4 |
| 最小客体 Full/Diff/FCDB/回滚 | GNU、musl 各开启/关闭跟踪 3 轮 |
| 双核 Linux + MMIO net/block + Diff + 自动恢复 + HTTP tmpfs 状态回滚 | GNU、musl 各连续 12 轮通过 |
| 双核 Linux、2GB/2M 大页、关闭跟踪、自动恢复 | GNU、musl 各连续 24 轮通过 |
| 部署现有模板（2GB/2M 大页、关闭跟踪），直连 FC 回滚 + SDK 命令 | 连续 12 轮通过 |

可复用测试脚本：[`tools/checkpoint-smoke.py`](../tools/checkpoint-smoke.py)、[`tools/checkpoint-linux-smoke.py`](../tools/checkpoint-linux-smoke.py)。脚本使用临时 VM/TAP，不连接业务虚拟机。构建和测试日志在 `build/v1.14.4-migration/`。

本机不支持 HDBSS ioctl，实测自动回退 `kvm-wp`；`FC_HDBSS_REQUIRED=1` 保留强制失败语义。HDBSS 硬件路径、x86_64 尚未实机验证。原地回滚拒绝 PCI、balloon、vsock、pmem、hotplug memory；需要相同 vCPU、内存布局、设备集合和 VMGenID 资源。回滚不会恢复外部磁盘、远端 TCP 会话或宿主机服务，块设备内容需要由调用方另外恢复。

最小客体与 Linux smoke 是功能验证，没有产生可用于对外比较的性能基准。最终 musl 产物已原子替换部署路径 `/fc-versions/v1.14.4/arm64/firecracker`，原文件已备份。FC 迁移时 SDK 自验证曾受旧 OC 的 49984 路由 502 阻断，见[当时的记录](../../deploy/generated/20261110-fc114-migration/REPORT.md)。随后已部署本仓库 OC，并设置 `FC_TRACK_DIRTY_PAGES=true`：checkpoint 接口恢复，59 项正确性检查全部通过，基准完成 48 次创建（42 次 incremental）和 21 次恢复，详见[OC 部署报告](../../deploy/generated/20261110-oc-redeploy/REPORT.md)。

## 构建与复测

```sh
cargo build --locked --release --target aarch64-unknown-linux-musl -p firecracker --bin firecracker
cargo check --locked --workspace --all-targets
cargo test --locked -p vmm --lib checkpoint
cargo test --locked -p vmm --lib vstate::memory::tests
cargo test --locked -p firecracker --lib
python3 tools/checkpoint-smoke.py \
  --firecracker build/cargo_target/aarch64-unknown-linux-musl/release/firecracker \
  --output build/checkpoint-smoke
python3 tools/checkpoint-linux-smoke.py \
  --firecracker build/cargo_target/aarch64-unknown-linux-musl/release/firecracker \
  --kernel /path/to/arm64/Image --busybox /path/to/static/arm64/busybox \
  --output build/checkpoint-linux-smoke --rounds 12
```

KVM 测试需要 `/dev/kvm`；Linux smoke 还需要权限创建和删除临时 TAP。当前主机 musl 编译使用额外的本机 UAPI 头文件目录，具体命令见构建日志旁的验证记录。

## 原始快照兼容修复（2026-11-11）

原始 `pause()`、`create_snapshot()` 实测发现：回退 pagemap dirty 功能时同时移除了 `/memory/dirty`，而 OC 仍依赖此接口。FC 保存 VM state 成功后，内存导出返回 400，最终 SDK 返回 500。此次补回接口，并使用 KVM/userspace 位图与独立累计集合实现兼容，保持 VM state 8.0.0 格式不变。

修复后 musl release 已替换到本机 FC 路径，OC 未重启。通过原始创建脚本执行三轮暂停/恢复、持久快照及三个独立克隆，91/91 项检查通过；再验证 Full/两轮增量 checkpoint、原地回滚后接原始暂停与持久快照，82/82 项通过。内存/磁盘完整 SHA256、权限、原有进程和克隆隔离性均验证通过。另有 API 76 项、内存 18 项、新增 direct-mem 2 项、checkpoint 5 项和 RPC 10 项测试通过；release smoke 覆盖跟踪开启/关闭各三轮及重复 dirty 查询。

独立累计位图每个宿主页增加一位运行时记录，2 GiB/4 KiB 页约增加 64 KiB（不含容器开销）；每次清 checkpoint epoch 时增加一次位图扫描。关闭跟踪时旧快照会完整导出，数据量可能增加。此次验证功能正确性，未重新执行性能基准；HDBSS 硬件路径和 x86_64 仍未实机验证。详细证据见[修复报告](../../deploy/generated/20261111-fc-dirty-memory-fix/REPORT.md)。
