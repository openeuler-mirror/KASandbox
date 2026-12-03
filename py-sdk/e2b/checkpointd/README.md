# checkpointd —— 沙箱 checkpoint / restore 的 SDK 层

给沙箱做**状态快照**并**回滚**：内存、vCPU、设备状态、磁盘，一次性存下来，
之后可以把沙箱原样放回那一刻。

## 它到底跑在哪

这一点最容易误会，先说清楚：

**沙箱里不需要 checkpointd 守护进程。** envd 仍在沙箱内负责命令和文件操作。
SDK 使用形如 `http://49984-<sandbox_id>.<domain>` 的地址请求 checkpoint，
其中 49984 是逻辑路由端口，**由宿主上的 orchestrator 应答**，不会转发进沙箱，
也不要求宿主对外监听 TCP 49984。
原因很直接：做一次 checkpoint 要暂停虚机、驱动 hypervisor 的快照接口，
这两件事沙箱内部谁也干不了。

所以：

- `is_running()` / `is_available()` 探的是**宿主侧那个服务**，不是沙箱内的什么进程。
  返回 True 说明接口应答，不保证创建、恢复或 guest 内 envd 已就绪；HTTP 502 返回
  False，超时、认证等错误会抛异常。
- checkpoint 存在**宿主本地**，跟着沙箱生死走 —— 沙箱销毁，checkpoint 一起没。
  这跟 E2B 的 snapshot API 不是一回事，后者是持久化的。
- SDK 使用独立路由端口和 proto；服务端需有对应的 orchestrator / Firecracker 支持。

## 模块结构

```
e2b/
├── checkpointd/                      # 底层通信
│   ├── api.py                        # /health 路由常量 + HTTP 错误映射
│   └── checkpoint/
│       ├── checkpoint_pb2.py         # protobuf 消息
│       ├── checkpoint_pb2.pyi        # 类型桩
│       └── checkpoint_connect.py     # Connect-RPC 客户端
├── sandbox/checkpoint/types.py       # 用户面向类型：CheckpointInfo
├── sandbox_sync/checkpoint.py        # 同步 Checkpoint
├── sandbox_async/checkpoint.py       # 异步 AsyncCheckpoint
├── connection_config.py              # checkpointd_port=49984 + get_checkpointd_url()
└── sandbox/main.py                   # SandboxBase 增加 checkpointd_api_url
```

RPC 错误映射复用 `e2b.envd.rpc.handle_rpc_exception()`；
认证复用沙箱自己的 traffic access token（已经在公共 header 里，
**不需要**额外的 Authorization header）。

## API

### `CheckpointInfo`

| 字段 | 类型 | 说明 |
|---|---|---|
| `checkpoint_id` | `str` | checkpoint ID |
| `name` | `Optional[str]` | 创建时指定的名称 |
| `created_at` | `Optional[int]` | 创建时间戳（秒）；当前 SDK 的 `create()` 不填充，通过 `list()` 获取 |
| `mem_mode` | `Optional[str]` | `"incremental"` / `"full"`，见下 |

`"incremental"` 表示这次只写了自上次 checkpoint 以来被改动的内存页；
`"full"` 表示保存了完整 guest 内存。这个字段只描述内存镜像的保存方式。

沙箱的第一次 checkpoint 通常需要完整基线，具体取决于服务端的根快照策略。
后续持续出现 `"full"` 时，应结合服务端日志检查脏页跟踪和增量链状态；
基线或增量链重建也可能触发全量保存，不能仅据此认定脏页跟踪关闭。

服务端不上报这个字段时为 `None`（老版本兼容）。

### 方法

| 方法 | 返回 | 说明 |
|---|---|---|
| `create(name=None, request_timeout=None)` | `CheckpointInfo` | 建一个 checkpoint |
| `restore(checkpoint_id, request_timeout=None)` | `bool` | 在同一沙箱内回滚到指定 ID，不接收名称 |
| `list(request_timeout=None)` | `List[CheckpointInfo]` | 列出本沙箱可见的 checkpoint |
| `delete(checkpoint_id, request_timeout=None)` | `bool` | 删除一个 checkpoint |
| `is_available(request_timeout=None)` | `bool` | checkpoint 接口是否应答 |
| `is_running(request_timeout=None)` | `bool` | 同上，旧名字，为兼容保留 |

同步：`sandbox.checkpoint.create()`；异步：`await sandbox.checkpoint.create()`。

`request_timeout` 的单位为秒，默认继承沙箱连接配置（未设置时为 60 秒），
传入 `0` 表示客户端不设超时，但服务端和代理仍可有独立截止时间。
`restore()` 报错或客户端超时后，guest 可能已经回滚，需先检查状态再决定后续操作。

源码安装见[用户指南 4.4.5](../../../docs/zh/e2b_user_guide.md#445-python-sdk-源码安装checkpoint-必需)，
完整的同步 / 异步示例、生命周期与故障排查见[用户指南 8.5](../../../docs/zh/e2b_user_guide.md#85-checkpoint-创建与恢复)。

## 重新生成

正路：

```bash
make generate-checkpointd      # buf + protoc-gen-connect-python
```

没有那套工具链时，`scripts/regen-checkpoint-pb.py` 能就地改序列化描述符，
只改真正要改的部分，不会把 buf managed 模式塞进去的那些选项弄丢。
