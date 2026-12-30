# Android 沙箱恢复耗时解读

在 OC 日志中搜索 `[ResumeSandbox] summary`，用 `traceID` 关联请求，用 `sandbox_id` 定位实例。嵌套调用共用一条 INFO 汇总。所有耗时都是经过的实际时间，包含调度和阻塞，单位为毫秒，按整微秒截断后换算。

先看 `window_ms` 和 `total_ms`，再在同一请求中比较资源等待、`resume_vm_ms` 和 `wait_envd_ready_ms`。字段按记录顺序输出，并发时顺序会变化。缓存命中、后端差异、提前失败或任务在汇总后才结束，都可能导致缺项。缺项不能按零统计，出现汇总也不能单独证明成功。

## 请求与恢复范围

| 字段 | 计时范围 |
| --- | --- |
| `window_ms` | 最外层 Begin 到汇总写日志前。通常覆盖 Server.Create 的处理窗口，直接调用 ResumeSandbox 时只覆盖该次恢复。 |
| `acquire_starting_slot_ms` | 申请节点启动名额，包括并发限制导致的排队。 |
| `templatecache_gettemplate_ms` | 调用模板缓存 GetTemplate 获取模板，可能触发模板加载。 |
| `server_parse_template_metadata_ms` | 复制请求配置、读取模板元数据并调整沙箱配置。 |
| `post_resume_lifecycle_setup_ms` | 注册生命周期、准备事件数据并发起异步发布，不等待发布完成。 |
| `total_ms` | Factory.ResumeSandbox 从内部起点到返回，包括资源初始化、VMM 恢复和等待 envd。 |

## 模板加载

| 字段 | 计时范围 |
| --- | --- |
| `storagetemplate_fetch_total_ms` | StorageTemplate.Fetch 整体耗时，含并行任务和收尾。 |
| `storagetemplate_fetch_set_local_snapfile_ms` | 设置已有的本地快照文件。 |
| `storagetemplate_fetch_newstoragefile_snapfile_ms` | 创建快照文件的存储对象。 |
| `storagetemplate_fetch_set_local_metafile_ms` | 设置已有的本地元数据文件。 |
| `storagetemplate_fetch_write_v1_metafile_ms` | 为旧版模板写入 v1 元数据文件。 |
| `storagetemplate_fetch_newstoragefile_metafile_ms` | 创建元数据文件的存储对象。 |
| `storagetemplate_fetch_newstorage_memfile_ms` | 创建内存文件的存储对象。 |
| `storagetemplate_fetch_newstorage_rootfs_ms` | 创建根文件系统的存储对象。 |
| `template_fetch_wait_ms` | Fetch 在 wg.Wait() 等待并行任务结束的时间，包含在 Fetch 总耗时内。 |

## 沙箱资源与 VMM 准备

| 字段 | 计时范围 |
| --- | --- |
| `new_sandbox_files_ms` | 初始化沙箱文件路径和相关对象。 |
| `t_memfile_ms` | 从模板获取内存文件。 |
| `t_disks_ms` | 从模板获取磁盘列表。 |
| `create_nbd_providers_ms` | 为磁盘创建 NBD 块设备提供器。 |
| `servememory_uffd_start_ms` | 调用 serveMemory 启动用户态缺页处理服务（UFFD）。 |
| `wait_network_slot_ms` | 等待网络槽位返回。 |
| `wait_rootfs_overlay_ms` | 等待根盘可写层提供器返回。 |
| `wait_memory_init_ms` | 等待内存初始化任务结束。 |
| `t_rootfs_ms` | 从模板取得根文件系统。 |
| `get_template_metadata_ms` | 恢复层再次调用模板 Metadata()，与服务层读取分别计时。 |
| `create_cgroup_ms` | 创建沙箱 cgroup。 |
| `parse_vmm_metadata_ms` | 解析并校验 VMM 后端与客户机操作系统类型。 |
| `vmmfactory_newprocess_ms` | 调用 VMM 工厂构造进程对象。实际启动在后续步骤。 |
| `t_snapfile_ms` | 从模板取得快照文件。 |
| `wait_uffd_promise_ms` | 等待 UFFD 对象返回。 |
| `resume_vm_ms` | 从构造 VMM 进程对象之后到后端恢复成功，包含获取快照、等待 UFFD 对象和后端启动流程。 |
| `wait_envd_ready_ms` | 等待客户机 envd 服务就绪，位于 resume_vm_ms 之后。 |

## Firecracker 进程构造与并行配置

| 字段 | 计时范围 |
| --- | --- |
| `fc_newprocess_build_start_script_ms` | 生成启动脚本。 |
| `fc_newprocess_stat_firecracker_binary_ms` | 检查 Firecracker 可执行文件。 |
| `fc_newprocess_stat_kernel_file_ms` | 检查内核文件。 |
| `fc_newprocess_build_exec_cmd_ms` | 构造 exec.Cmd。以上四项属于 vmmfactory_newprocess_ms。 |
| `fc_configure_setup_io_writers_ms` | 配置进程输出流。 |
| `fc_configure_cmd_start_ms` | 执行 cmd.Start() 启动子进程。 |
| `fc_configure_wait_fc_socket_ms` | 启动后轮询 API socket 路径直到 os.Stat 成功，包含轮询和调度延迟，不能据此判断 API 已可响应。 |
| `fc_resume_symlink_dev_null_ms` | 建立指向 /dev/null 的占位链接。 |
| `configured_fc_ms` | 配置 FC 的整个分支，包含输出流、启动和等待 socket。 |
| `wait_uffd_socket_ready_ms` | 并行等待 UFFD socket 路径出现。 |
| `get_rootfs_provider_path_ms` | 取得根盘提供器路径。 |
| `symlink_real_rootfs_ms` | 建立指向实际根盘的链接，与取路径在同一分支。 |
| `configure_group_ms` | 启动以上三个并行分支后，在 eg.Wait() 中等待全部结束的时间。 |

## Firecracker 快照加载与恢复

| 字段 | 计时范围 |
| --- | --- |
| `fc_loadsnapshot_get_snapfile_path_ms` | 取得快照文件路径。 |
| `fc_api_load_snapshot_ms` | 发出 LoadSnapshot 请求到调用返回。 |
| `fc_loadsnapshot_wait_uffd_ready_ms` | 加载请求返回后等待 UFFD 就绪信号。 |
| `load_snapshot_ms` | 整个 loadSnapshot 调用，包含以上三项。 |
| `resumevm_fc_api_ms` | 调用 FC ResumeVM API 的耗时，仅覆盖恢复指令。 |
| `hash_access_token_ms` | 计算访问令牌哈希。 |
| `setmmds_fc_api_ms` | 调用 FC API 写入实例元数据（MMDS）。 |

## StratoVirt 恢复

| 字段 | 计时范围 |
| --- | --- |
| `unpack_snapshot_ms` | 解包快照。 |
| `get_rootfs_path_ms` | 取得根盘路径。 |
| `get_uffd_sock_path_ms` | 取得 UFFD socket 路径。 |
| `start_sv_ms` | 启动并配置 StratoVirt。 |
| `sv_wait_uffd_ready_ms` | 等待 UFFD 就绪信号。 |
| `sv_set_mmds_config_ms` | 设置 MMDS 配置。 |
| `sv_set_mmds_data_ms` | 写入 MMDS 数据。 |

## 并发压测时如何判断瓶颈

- 网络、根盘和内存并行初始化，主流程依次等待。例如网络等了 30 ms，根盘只等了 0.1 ms，说明轮到根盘时它已接近完成，无法据此推断根盘只用了 0.1 ms。
- 如果 `resume_vm_ms` 较高，先对比 `configure_group_ms` 和 `load_snapshot_ms`。前者高时比较 FC 配置、UFFD socket 和根盘分支。后者高时区分 API 调用与 UFFD 就绪等待。
- 例如同一请求中 `resume_vm_ms` 为 37 ms，`resumevm_fc_api_ms` 为 0.6 ms，说明大部分时间花在恢复指令之外。该分支没有单独的预取等待字段，不能把差额直接归因于预取。
- 父项包含子项，并行分支存在重叠。按后端和成功状态分组，分别报告各字段样本数和 P50、P95。定位长尾时回查慢请求本身，避免将不同请求的分位数相加或相减。
