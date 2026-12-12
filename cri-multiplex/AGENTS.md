# AGENTS.md — cri-multiplex

## Project

Go 1.23+ module (`github.com/cri-multiplex`). CRI gRPC multiplexer that routes pod/container operations between **containerd** (real) and **E2B** (mock/stub) based on `RuntimeHandler`.

## Commands

This module is not part of the parent repo's `go.work`; run Go commands with `GOWORK=off`
(or from outside the workspace).

```
GOWORK=off go build ./...              # build all packages
GOWORK=off go build ./cmd/cri-multiplex # build binary
GOWORK=off go vet ./...                 # static check
GOWORK=off go test ./...                # unit tests (fake orchestrator / mock envd; no root needed)
```

No Makefile, no CI.

## CLI

```
cri-multiplex \
  -socket /run/cri-multiplex.sock \
  -containerd-socket /run/containerd/containerd.sock \
  -orchestrator-address localhost:5008
```

- `-socket` — Unix socket this server listens on (default `/run/cri-multiplex.sock`)
- `-containerd-socket` — upstream containerd socket (default `/run/containerd/containerd.sock`)
- `-orchestrator-address` — E2B orchestrator gRPC target (default `localhost:5008`)
- `-admin-socket` — node-local admin gRPC socket for Pause/Checkpoint/GetSandboxRuntime and the E2BSandboxService lifecycle API (default `/run/cri-multiplex/admin.sock`)
- `-node-name` — Kubernetes node name recorded in runtime facts (defaults to `NODE_NAME` env)
- `-hide-sandbox-label` — hide E2B sandboxes carrying this label (`key=value`, e.g. `flux-sandbox.io/direct=true`) from `ListPodSandbox`/`ListContainers`, so kubelet's orphan-sandbox GC never sees them (agent-direct `RunPodSandbox` without a K8s Pod object). Empty = visible (default, legacy behavior)
- `-cni-pool-enabled` — E2B CNI netns/veth 预热池总开关（默认 false = 关闭）。需与 `-cni-pool-size > 0` 同时设置才生效。开启后后台协程提前执行完整 CNI ADD（netns 创建 + veth 配对 + host-local IPAM 分配），`RunPodSandbox` 直接从池中取用，规避并发创建时 CNI 插件链的串行瓶颈；有 RunPodSandbox 在途时预热自动暂停，创建优先；池空时回退为实时 CNI ADD。进程启动时自动清理上一轮遗留的预热池 entry（新命名可完整 CNI DEL 释放 IPAM，旧命名仅删 netns）。详见《CNI 并发创建优化与池化改造.md》
- `-cni-pool-size` — E2B CNI netns/veth 预热池容量（默认 0 = 关闭），仅在 `-cni-pool-enabled` 同时开启时生效
- `-cni-del-timeout` — 单次 CNI DEL 的独立 detached 超时（默认 30s）。DEL 剥离调用方 ctx 的取消信号，kubelet/crictl 超时只影响调用方返回，不再 SIGKILL bridge 插件留下半删规则/租约（由 CleanupManager 重试补齐）
- `-cni-del-concurrency` — 并发 CNI DEL 上限（默认 16，0 = 默认，-1 = 不限制）。大量沙箱并发删除时用信号量压住 xtables.lock 竞争，避免单次 DEL 被拖过 deadline（历史上观察到 14~25s 被杀）
- `SANDBOX_HOSTPORT_POOL_START` / `SANDBOX_HOSTPORT_POOL_END`（环境变量）— HostPort 写法①自动分配的宿主端口池范围（默认 20000/29999），启动时校验（≥1024、start<end、不重叠 NodePort 段 30000-32767），非法 fail-fast

Requires root or write access to `/run/` for the socket.

## Architecture

```
cmd/cri-multiplex/main.go   — entrypoint, wires engines + server + admin server
pkg/engine/engine.go        — RuntimeEngine interface (all CRI methods)
pkg/engine/container.go     — ContainerEngine: real gRPC client to containerd
pkg/engine/e2b.go           — E2BEngine interface + factory
pkg/engine/grpc_e2b.go      — gRPC backend: orchestrator SandboxService client
pkg/engine/sandbox_create.go — createE2BSandbox: shared sandbox-create lifecycle (CNI/HostPort/tracker/stateStore) used by RunPodSandbox and AdminCreate; 入口按 sandboxID 做 singleflight 去重（并发重复请求复用首个请求结果），主体全程持有 per-sandbox 操作锁，与同 ID 清理路径互斥
pkg/engine/admin_ops.go     — AdminPause/AdminCheckpoint/AdminGetRuntime + sandbox operation lock (tryLockSandbox / blocking lockSandbox；createE2BSandbox 与 cleanupSandboxResources 也经此锁互斥)
pkg/engine/admin_sandbox.go — AdminCreate/AdminUpdate/AdminList/AdminDelete/AdminListCachedBuilds (E2BSandboxService engine impl)
pkg/orchestrator/           — generated proto types + gRPC client for SandboxService
proto/orchestrator.proto    — proto source copied from infra/packages/orchestrator/
pkg/admin/                  — generated admin proto types + node-local admin gRPC server
proto/admin.proto           — admin proto source: E2BSandboxAdminService (Pause/Checkpoint/GetSandboxRuntime) + E2BSandboxService (orchestrator-shaped lifecycle API)
pkg/server/mux.go           — MuxServer: gRPC server, routes by RuntimeHandler
test/test_pod_default.json  — sample pod sandbox config for manual testing
```

### Routing logic (mux.go)

- **RunPodSandbox**: if `RuntimeHandler == "e2b"` → E2BEngine, else → ContainerEngine. Stores pod→engine mapping in `podRoutes`.
- **CreateContainer**: looks up parent pod via `podRoutes`, stores container→engine in `containerRoutes`.
- **All other container/pod ops**: resolve engine via the route maps.
- **List\*** ops (pods, containers, images, stats): fan-out to both engines concurrently, merge results.
- **Image ops** (Status, Pull, Remove, FsInfo): try containerd first, fall back to E2B on error.
- **Status/Version/UpdateRuntimeConfig**: always delegate to containerd only.
- **GetContainerEvents**: returns error (not supported by multiplexer).

### E2BEngine

`E2BEngine` uses the E2B orchestrator's `SandboxService` gRPC API.

Dials the E2B orchestrator's `SandboxService` gRPC (port 5008).

| CRI method | Orchestrator RPC | Notes |
|---|---|---|
| `RunPodSandbox` | `Create` | sandboxID = `e2b-{UID}`; E2B config extracted from CRI annotations |
| `StopPodSandbox` | `Delete` | Destroy VM at stop time (idempotent, async in orchestrator); CNI DEL / port / route cleanup stays in `RemovePodSandbox` |
| `RemovePodSandbox` | `Delete` | Hard destroy (idempotent no-op if already deleted at stop) + CNI DEL + route cleanup, via CleanupManager with retry |
| `PodSandboxStatus` | `List` + client-side filter | No Get-by-ID RPC exists |
| `ListPodSandbox` | `List` | Maps `RunningSandbox` → CRI `PodSandbox` |

### Shared CRI annotations (`e2b.dev/*`)

Set on `PodSandboxConfig.Annotations`:

| Annotation | Default |
|---|---|
| `e2b.dev/template-id` | none |
| `e2b.dev/build-id` | `"latest"` |
| `e2b.dev/team-id` | `"cri-multiplex"` |
| `e2b.dev/sandbox-id` | none (derived from Pod UID); stable logical sandbox ID, lowercase letters/digits only, 1-64 chars（与 envd proxy `^[a-z0-9]+$` 对齐，含 `-` 会在 envd 侧 400） |
| `e2b.dev/vcpu` | `1` |
| `e2b.dev/ram-mb` | `2048` |
| `e2b.dev/allow-internet` | `true` |
| `e2b.dev/expose-ports` | none — HostPort 暴露，逗号分隔，每条目三种写法：`P`（池内自动分配）/ `P:H`（指定宿主端口）/ `P:H1-H2`（区间内取空闲端口）；malformed → `InvalidArgument`，任一分配失败（含池耗尽）→ 整个沙箱创建失败并完整回滚 |

### Per-sandbox egress 代理注解（`cri-multiplex.dev/*`）

同样设在 `PodSandboxConfig.Annotations`，由 cri-multiplex 摘出并入 `SandboxConfig.Metadata` 透传给 orchestrator（label 存在同 key 时注解优先），取值在 `createE2BSandbox` 前置校验（`validateEgressConfig`），非法一律 `InvalidArgument` fail-fast。详见《E2B原生网络沙箱按 netns 起 per-sandbox 代理进程详细设计与实现步骤.md》§3.2/§6.1。

| Annotation | Default |
|---|---|
| `cri-multiplex.dev/egress-mode` | 空 = 未指定（由 orchestrator 按 §8.2 推导：节点具备 per-sandbox 能力且携带身份注解 → `per-sandbox`，否则 `off`）；取值限 `per-sandbox`/`off` |
| `cri-multiplex.dev/egress-upstream` | 节点 `SANDBOX_PROXY_UPSTREAM` | 仅 per-sandbox 消费：`http(s)://[user:pass@]host:port` 覆盖本沙箱上游代理；`off` = 拦截后直连不走上游 |
| `cri-multiplex.dev/sandbox-mis` | 空 | 沙箱身份（代理进程 env `SANDBOX_MIS`）；`egress-mode=per-sandbox` 显式指定时必填，否则 `InvalidArgument` |
| `cri-multiplex.dev/egress-profile` | `internal` | 仅支持 `internal`（代理进程 env `SPOTBOX_PROFILE`；internal 下 `X-AI-UserId` 取 `SANDBOX_ID`、策略 `id_type=virtual`），其它取值 `InvalidArgument` |
| `cri-multiplex.dev/egress-mitm` | `true` | 取值限 `true`/`false`，MITM 门控（前提：模板镜像已内置代理 CA）；显式 `false` 派生 per-sandbox no-MITM 配置 |

CRI `Labels` → SandboxConfig `Metadata` (gRPC backend). CRI `Metadata.Uid` → `SandboxId`, `Metadata.Name` → `Alias`.

### Proto sync

`proto/orchestrator.proto` is copied from `infra/packages/orchestrator/orchestrator.proto`. To regenerate:

```bash
protoc \
  --go_out=. --go_opt=module=github.com/cri-multiplex \
  --go-grpc_out=. --go-grpc_opt=module=github.com/cri-multiplex \
  --experimental_allow_proto3_optional \
  -I proto -I /usr/include \
  proto/orchestrator.proto
```

Keep the proto in sync when the upstream orchestrator proto changes.

`proto/admin.proto` is cri-multiplex's own node-local admin API. It imports `orchestrator.proto`
（E2BSandboxService 直接复用 orchestrator SandboxService 的消息类型），so both files must be
compiled together:

```bash
protoc \
  --go_out=. --go_opt=module=github.com/cri-multiplex \
  --go-grpc_out=. --go-grpc_opt=module=github.com/cri-multiplex \
  --experimental_allow_proto3_optional \
  -I proto -I /usr/include \
  proto/orchestrator.proto proto/admin.proto
```

### Admin socket services

Two services share the admin unix socket:

- **E2BSandboxAdminService** — Pause/Checkpoint with operation-id idempotency, plus GetSandboxRuntime.
- **E2BSandboxService** — orchestrator-shaped lifecycle API (message types reused from
  `orchestrator.proto`), **not a pass-through**: `Create` runs the full cri-multiplex lifecycle via
  `createE2BSandbox` (CNI incl. prewarm pool, HostPort, tracker, stateStore; `config.sandbox_id`
  required, used as both cri id and e2b id; expose-ports taken from `config.metadata` under the
  same `e2b.dev/expose-ports` key; envd token taken from `config.envd_access_token`); `Delete` is
  Stop+Remove in one call
  (blocking sandbox operation lock + `cleanupSandboxResourcesLocked`, idempotent OK when missing);
  `Update`/`List`/`ListCachedBuilds` are thin forwards. Always enabled.

## Key constraints

- ContainerEngine uses lazy-init gRPC connection (`sync.Once` on first call). `Close()` must be called via defer in main.
- gRPC backend uses lazy-init connection (`sync.Mutex` guarding one-shot dial).
- Both `RuntimeService` and `ImageService` are registered on the same gRPC server.
- Embeds `UnimplementedRuntimeServiceServer` and `UnimplementedImageServiceServer` — adding new CRI methods requires implementing them or they will panic.
- `annTemplateID` (`e2b.dev/template-id`) is defined in `e2b.go`.

## PerfTrace 打点（性能采集）

`createE2BSandbox` 成功路径输出单行 `[PerfTrace]` 日志（通用 `k=v`，新增字段直接追加）：

```
[PerfTrace] sandbox=<uid> cni_ms=<n> cni_source=<pool|direct|disabled> cni_netns_ms=<n> cni_loup_ms=<n> \
  cni_plugin_ms=<n> cni_parse_ms=<n> orch_create_ms=<n> hostport_ms=<n> persist_ms=<n> total_ms=<n>
[PerfTrace] sandbox=<uid> route_persist_ms=<n>   # mux.go saveRoute（SaveRoute 全量刷盘），单独一行
```

- `cni_*` 子字段仅 direct ADD 路径填写，池化命中为 0；`persist_ms` 是 `SaveE2BPod`（全量 MarshalIndent + fsync + rename，全局互斥锁）的墙钟耗时（含锁排队）。
- 采集脚本：`e2b-verify/28_bulk_concurrency_standalone.sh`（单机）、`29_bulk_concurrency_multinode.sh`（多节点），按 `[PerfTrace]` 解析统计 avg/p50/p90/p99。
- 端到端基准：`e2b-verify/32_bulk_runp_concurrent.py`（并发栅栏同时发起 N 个 RunPodSandbox，输出分位数与 `[BulkResult]` 机读行，可选 `--cleanup`）；`e2b-verify/33_multi_round_benchmark.sh`（连续多轮跑 32 号脚本并附带环境指纹：负载/内存/大页/netns 泄漏数等，用于跨轮对比稳定性）。

