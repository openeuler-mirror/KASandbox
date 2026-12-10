"""SDK 创建引擎：与用户 max_test 脚本完全一致的 Sandbox.create 分批并发实现。

从 max_test_e2b_with_exec_command_with_batch_until_sucess.current.py 移植核心语义：
SDK `Sandbox.create(template, timeout=3600)`、ThreadPoolExecutor 每批 ≤600 并发、
失败自动补充（≤10 轮）、成功沙箱全部保留实例直到统一销毁。

默认固化用户脚本中验证有效的两个客户端优化（可用环境变量关闭）：
- 共享 API client（E2B_SDK_CLIENT_POC_MODE=shared-api-client，默认开）：全部线程复用
  同一个预建 API client，消除每线程构建 ConnectionConfig/transport 的开销与竞争；
  置空该变量可关闭。仅替换 client 获取方式，不修改已安装的 SDK 文件。
- barrier 同步起跑（E2B_CREATE_BARRIER，默认开）：批内全部线程在 barrier 处等待，
  主线程放行后同一瞬间发出请求，wall 从放行瞬间起算，消除线程池 ramp-up 抖动；
  设为 0/false/off 可关闭。

齐发方式（batch_create 的 burst=True，scale 默认使用）：请求内容取自 SDK 实际要发出的
创建请求，先建好全部连接，再由一个线程连续写出，全部请求在约 1ms 内到达 API，
不受线程调度与解释器锁影响。
"""

from __future__ import annotations

import json
import os
import selectors
import socket
import threading
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from typing import Any

from e2b import Sandbox
from e2b.connection_config import ConnectionConfig

import e2b.sandbox_sync.sandbox_api as sandbox_api_module

from ..e2e_sdk_common import sdk_options
from .client import TimedResult, fetch_started_at_map
from .common import BenchContext

# 与用户脚本保持一致的常量
BATCH_SIZE = 600  # 每批并发创建的最大数量（超过则分批）
MAX_RETRY_ROUNDS = 10  # 失败补充创建的最大轮数，防止无限循环
CREATE_TIMEOUT = 3600  # 沙箱生命周期秒数（与脚本一致，服务端兜底回收）
DESTROY_CONCURRENCY = 32  # 统一销毁的并发度（串行 kill 在数百沙箱时卡顿）

# 固化用户脚本验证有效的两个客户端优化；置空/关闭环境变量可回退原行为
_SHARED_CLIENT_ENABLED = (
    os.environ.get("E2B_SDK_CLIENT_POC_MODE", "shared-api-client").strip().lower()
    == "shared-api-client"
)
_BARRIER_ENABLED = os.environ.get("E2B_CREATE_BARRIER", "1").strip().lower() in {
    "1",
    "true",
    "yes",
    "on",
}

_original_get_api_client = sandbox_api_module.get_api_client
_shared_api_client = None


def _ensure_shared_api_client() -> None:
    """预建并全局共享一个 SDK API client，消除每线程客户端构建开销。"""
    global _shared_api_client
    if not _SHARED_CLIENT_ENABLED or _shared_api_client is not None:
        return

    client = _original_get_api_client(ConnectionConfig())
    try:
        client.get_httpx_client()
    except AttributeError:
        pass
    _shared_api_client = client
    sandbox_api_module.get_api_client = lambda *args, **kwargs: client


class _BurstCaptured(Exception):
    """齐发取请求内容时用来中止 SDK 发送的内部异常。"""


class _BurstSandbox:
    """齐发创建出的沙箱句柄：只保留销毁所需的 sandbox_id 与 kill()。"""

    def __init__(self, sandbox_id: str) -> None:
        self.sandbox_id = sandbox_id

    def kill(self) -> bool:
        return Sandbox.kill(self.sandbox_id, **sdk_options())


_burst_requests: dict[tuple[str, int], dict[str, Any] | None] = {}


def _burst_request(template: str, timeout: int) -> dict[str, Any] | None:
    """取 SDK 创建沙箱时要发出的 HTTP 请求（在发出前截住，不会真的创建），供齐发复用。

    只支持明文 HTTP；取不到或 API 为 HTTPS 时返回 None，调用方退回线程方式。
    """
    key = (template, timeout)
    if key in _burst_requests:
        return _burst_requests[key]

    client = _shared_api_client or _original_get_api_client(ConnectionConfig())
    httpx_client = client.get_httpx_client()
    captured: dict[str, Any] = {}

    def _hook(request) -> None:
        if request.method == "POST" and request.url.path.rstrip("/").endswith("/sandboxes"):
            request.read()
            captured.update(
                scheme=request.url.scheme,
                host=request.url.host,
                port=request.url.port or 80,
                target=request.url.raw_path,
                headers=list(request.headers.raw),
                body=request.content,
            )
            raise _BurstCaptured

    patched = sandbox_api_module.get_api_client
    sandbox_api_module.get_api_client = lambda *args, **kwargs: client
    httpx_client.event_hooks["request"].append(_hook)
    try:
        # 正常情况下请求在钩子里被截住；万一真的建出了沙箱，立即销毁
        Sandbox.create(template, timeout=timeout, **sdk_options()).kill()
    except Exception:
        pass
    finally:
        httpx_client.event_hooks["request"].remove(_hook)
        sandbox_api_module.get_api_client = patched

    request = None
    if captured.get("scheme") == "http":
        skip = {b"connection", b"accept-encoding", b"content-length", b"host"}
        head = [
            b"POST " + captured["target"] + b" HTTP/1.1",
            f"Host: {captured['host']}:{captured['port']}".encode(),
            b"Connection: close",
            b"Accept-Encoding: identity",
            f"Content-Length: {len(captured['body'])}".encode(),
        ]
        head += [name + b": " + value for name, value in captured["headers"] if name.lower() not in skip]
        request = {
            "address": (captured["host"], captured["port"]),
            "raw": b"\r\n".join(head) + b"\r\n\r\n" + captured["body"],
        }
    _burst_requests[key] = request
    return request


def _burst_sandbox_id(response: bytes) -> str:
    """从一条完整的 HTTP 响应里取 sandboxID；状态码非 2xx 或内容不合法时抛异常。"""
    head, _, body = response.partition(b"\r\n\r\n")
    status = head.split(b" ", 2)[1:2]
    if b"transfer-encoding: chunked" in head.lower():
        body = body[body.find(b"{") : body.rfind(b"}") + 1]
    if not status or not status[0].startswith(b"2"):
        raise RuntimeError(f"HTTP {status[0].decode(errors='replace') if status else '?'}: {body[:200]!r}")
    return json.loads(body)["sandboxID"]


def _burst_launch(request: dict[str, Any], count: int, batch_num: int) -> tuple[list[dict[str, Any]], float, float]:
    """齐发一批创建请求，返回（各请求结果、起跑的 perf_counter、起跑的墙钟时刻）。

    连接在计时前建好；起跑后由当前线程连续写出全部请求，再用一个选择器收响应，
    单个请求的耗时为起跑到该响应收完。
    """
    socks = []
    for _ in range(count):
        sock = socket.create_connection(request["address"], timeout=60)
        sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        socks.append(sock)
    time.sleep(0.2)  # 等服务端接受完全部连接

    release_wall = time.time()
    batch_start = time.perf_counter()
    for sock in socks:
        sock.sendall(request["raw"])

    selector = selectors.DefaultSelector()
    buffers: dict[socket.socket, bytes] = {}
    task_ids = {sock: batch_num * 1000 + index for index, sock in enumerate(socks)}
    for sock in socks:
        sock.setblocking(False)
        selector.register(sock, selectors.EVENT_READ)
        buffers[sock] = b""

    items: list[dict[str, Any]] = []
    deadline = time.monotonic() + 600
    while buffers and time.monotonic() < deadline:
        for key, _ in selector.select(timeout=1):
            sock = key.fileobj
            try:
                chunk = sock.recv(65536)
            except BlockingIOError:
                continue
            except OSError:
                chunk = b""
            if chunk:
                buffers[sock] += chunk
                continue
            # 请求带 Connection: close，服务端关闭连接即响应收完
            elapsed = time.perf_counter() - batch_start
            selector.unregister(sock)
            response = buffers.pop(sock)
            try:
                sandbox_id = _burst_sandbox_id(response)
                items.append({
                    "ok": True,
                    "task_id": task_ids[sock],
                    "sandbox_id": sandbox_id,
                    "create_time_s": elapsed,
                    "request_wall": release_wall,
                    "instance": _BurstSandbox(sandbox_id),
                })
            except Exception as exc:
                items.append({
                    "ok": False,
                    "task_id": task_ids[sock],
                    "error": f"{type(exc).__name__}: {exc}",
                    "total_time_s": elapsed,
                    "instance": None,
                })
    for sock in buffers:
        items.append({
            "ok": False,
            "task_id": task_ids[sock],
            "error": "TimeoutError: 等待响应超时",
            "total_time_s": time.perf_counter() - batch_start,
            "instance": None,
        })
    for sock in socks:
        sock.close()
    return items, batch_start, release_wall


def percentile(sorted_values: list[float], pct: float) -> float | None:
    """线性插值百分位（与用户脚本口径一致；输入需升序，空列表返回 None）。"""
    if not sorted_values:
        return None
    if len(sorted_values) == 1:
        return sorted_values[0]
    index = (len(sorted_values) - 1) * pct / 100
    lower = int(index)
    upper = min(lower + 1, len(sorted_values) - 1)
    weight = index - lower
    return sorted_values[lower] * (1 - weight) + sorted_values[upper] * weight


def percentile_metrics(create_times_ms: list[float]) -> dict[str, float | None]:
    """由创建耗时样本（毫秒）产出 P50/P90/P99/max，与脚本「新增汇总」口径一致。"""
    ordered = sorted(create_times_ms)

    def _rounded(value: float | None) -> float | None:
        return round(value, 1) if value is not None else None

    return {
        "create_p50_ms": _rounded(percentile(ordered, 50)),
        "create_p90_ms": _rounded(percentile(ordered, 90)),
        "create_p99_ms": _rounded(percentile(ordered, 99)),
        "create_max_ms": _rounded(ordered[-1] if ordered else None),
    }


def latency_stats(samples_ms: list[float], prefix: str = "") -> dict[str, float | None]:
    """单操作耗时统计：avg / p50 / p90 / p95 / max（毫秒，线性插值百分位）。

    prefix 为空时键名为 avg_ms/p50_ms/...；否则为 <prefix>_avg_ms/...（如 destroy_avg_ms）。
    """
    ordered = sorted(samples_ms)

    def _rounded(value: float | None) -> float | None:
        return round(value, 1) if value is not None else None

    def _key(name: str) -> str:
        return f"{prefix}_{name}_ms" if prefix else f"{name}_ms"

    return {
        _key("avg"): _rounded(sum(ordered) / len(ordered)) if ordered else None,
        _key("p50"): _rounded(percentile(ordered, 50)),
        _key("p90"): _rounded(percentile(ordered, 90)),
        _key("p95"): _rounded(percentile(ordered, 95)),
        _key("max"): _rounded(ordered[-1] if ordered else None),
    }


def create_one(template: str, task_id: int, *, timeout: int = CREATE_TIMEOUT) -> dict[str, Any]:
    """创建单个沙箱（仅创建不销毁），返回结果 dict（成功时含存活实例 instance）。

    与用户脚本 create_sandbox 一致：perf_counter 包住 Sandbox.create；不带 metadata。
    request_wall 为请求发出前的墙钟时刻（epoch 秒），供服务端真值回读计算 server_ms。
    """
    request_wall = time.time()
    start = time.perf_counter()
    try:
        sbx = Sandbox.create(template, timeout=timeout, **sdk_options())
        create_time = time.perf_counter() - start
        return {
            "ok": True,
            "task_id": task_id,
            "sandbox_id": sbx.sandbox_id,
            "create_time_s": create_time,
            "request_wall": request_wall,
            "instance": sbx,
        }
    except Exception as exc:
        return {
            "ok": False,
            "task_id": task_id,
            "error": f"{type(exc).__name__}: {exc}",
            "total_time_s": time.perf_counter() - start,
            "instance": None,
        }


def batch_create(
    ctx: BenchContext,
    template: str,
    target_num: int,
    *,
    concurrency: int,
    burst: bool = False,
) -> dict[str, Any]:
    """分批并发创建 target_num 个沙箱，失败自动补充（与脚本 batch_create_sandboxes 一致）。

    burst=True 时用齐发方式发起（见模块说明），取不到请求内容时退回线程方式。

    每批并发 min(BATCH_SIZE, concurrency, 剩余数)，批内失败数在下一批自动补充，
    最多 MAX_RETRY_ROUNDS 轮；默认 barrier 同步起跑（E2B_CREATE_BARRIER=0 关闭），
    wall 从 barrier 放行瞬间起算。成功沙箱实例保留在返回值的
    instances 中（存活），sandbox_id 同时登记进 ctx.created_ids 作为残留清理兜底。
    每批结束后在计时窗外回读服务端 startedAt，server_times_ms 为剔除客户端开销的
    服务端创建耗时样本（server_ms = startedAt - 请求发出时刻，要求与 API 同机时钟）。
    """
    _ensure_shared_api_client()
    burst_request = _burst_request(template, CREATE_TIMEOUT) if burst else None
    if burst and burst_request is None:
        ctx.note("齐发方式取不到 SDK 请求内容（API 非明文 HTTP 或请求未发出），本批改用线程方式发起")

    results: list[dict[str, Any]] = []
    instances: list[Any] = []
    create_times_ms: list[float] = []
    server_times_ms: list[float] = []
    first_request_wall: float | None = None
    last_started_epoch: float | None = None
    errors: list[str] = []
    batch_size = max(1, min(BATCH_SIZE, concurrency))

    print(f"\n{'=' * 70}")
    print(
        f"开始创建 {target_num} 个沙箱"
        f"（每批并发 ≤{batch_size}，失败自动补充 ≤{MAX_RETRY_ROUNDS} 轮）..."
    )

    success_count = 0
    retry_round = 0
    batch_num = 1
    start_time = time.perf_counter()

    while success_count < target_num:
        remaining = target_num - success_count
        current_batch = min(batch_size, remaining)
        if current_batch <= 0:
            break

        print(
            f"\n--- 第 {batch_num} 批：并发创建 {current_batch} 个沙箱"
            f"（进度: {success_count}/{target_num}）---"
        )
        barrier = threading.Barrier(current_batch + 1) if _BARRIER_ENABLED else None
        batch_success = 0
        batch_failed = 0
        batch_items: list[dict[str, Any]] = []

        def _task(index: int) -> dict[str, Any]:
            if barrier is not None:
                try:
                    barrier.wait(timeout=600)
                except threading.BrokenBarrierError:
                    pass
            return create_one(template, batch_num * 1000 + index)

        def _record(item: dict[str, Any]) -> None:
            nonlocal batch_success, batch_failed, success_count
            results.append(item)
            batch_items.append(item)
            if item["ok"]:
                batch_success += 1
                success_count += 1
                instances.append(item["instance"])
                create_times_ms.append(item["create_time_s"] * 1000)
                ctx.track(item["sandbox_id"])
                print(
                    f"[成功] 任务 {item['task_id']:4d} | "
                    f"启动耗时: {item['create_time_s']:.2f}s | "
                    f"沙箱ID: {item['sandbox_id'][:8]}..."
                )
            else:
                batch_failed += 1
                errors.append(item["error"])
                print(
                    f"[失败] 任务 {item['task_id']:4d} | "
                    f"耗时: {item['total_time_s']:.2f}s | "
                    f"原因: {item['error'][:50]}"
                )

        if burst_request is not None:
            prepare_start = time.perf_counter()
            burst_items, batch_start, release_wall = _burst_launch(burst_request, current_batch, batch_num)
            start_time += batch_start - prepare_start  # 建连接在起跑之前，不计入整批耗时
            for item in burst_items:
                _record(item)
        else:
            with ThreadPoolExecutor(max_workers=current_batch) as executor:
                futures = [executor.submit(_task, i) for i in range(current_batch)]
                if barrier is not None:
                    try:
                        barrier.wait(timeout=600)
                    except threading.BrokenBarrierError:
                        pass
                # wall 从 barrier 放行瞬间起算，消除线程池 ramp-up 抖动
                batch_start = time.perf_counter()
                release_wall = time.time()
                for future in as_completed(futures):
                    _record(future.result())

        batch_duration = time.perf_counter() - batch_start
        for item in batch_items:
            item["release_wall"] = release_wall  # 起跑的墙钟时刻，耗时分解的整批时间线用
        print(
            f"--- 第 {batch_num} 批完成，成功: {batch_success}, "
            f"失败: {batch_failed}, 耗时 {batch_duration:.2f}秒 ---"
        )

        # 服务端真值回读（计时窗外）：startedAt 由 API 在 orchestrator 创建完成时写入，
        # server_ms = startedAt - 请求发出时刻，剔除全部客户端 Python 开销
        batch_ids = [item["sandbox_id"] for item in batch_items if item["ok"] and item["sandbox_id"]]
        if batch_ids:
            started_map = fetch_started_at_map(ctx.client, batch_ids)
            missed = 0
            for item in batch_items:
                if not item["ok"] or not item["sandbox_id"]:
                    continue
                # 整批服务端跨度起点：最早请求发出（即使该沙箱 startedAt 回读缺失）
                if first_request_wall is None or item["request_wall"] < first_request_wall:
                    first_request_wall = item["request_wall"]
                epoch = started_map.get(item["sandbox_id"])
                if epoch is None:
                    missed += 1
                    continue
                server_ms = (epoch - item["request_wall"]) * 1000
                item["server_time_ms"] = round(server_ms, 1)
                server_times_ms.append(server_ms)
                if last_started_epoch is None or epoch > last_started_epoch:
                    last_started_epoch = epoch
            if missed:
                ctx.note(f"第 {batch_num} 批：{missed} 个沙箱 startedAt 回读缺失，server_* 样本减少")

        batch_num += 1
        retry_round += 1

        # 有失败且未达目标时自动补充创建，达到最大轮数则放弃
        if batch_failed > 0 and success_count < target_num:
            need_supplement = target_num - success_count
            print(f"⚠️  检测到 {batch_failed} 个失败，还需补充创建 {need_supplement} 个沙箱以达到目标...")
            if retry_round >= MAX_RETRY_ROUNDS:
                print(f"⚠️  警告：已达到最大重试次数 {MAX_RETRY_ROUNDS}，停止补充创建")
                break

    wall_s = time.perf_counter() - start_time
    failed_count = target_num - success_count
    server_batch_span_ms = (
        round((last_started_epoch - first_request_wall) * 1000, 1)
        if first_request_wall is not None and last_started_epoch is not None
        else None
    )

    if server_times_ms and min(server_times_ms) < 0:
        ctx.note(
            "存在负数 server_ms：startedAt 早于请求发出时刻，说明脚本机与 API 机"
            "时钟不同步（server_* 口径要求同机部署），本次 server_* 数据不可信"
        )

    print("\n【本轮结果】")
    print(f"  目标创建数: {target_num} | 实际成功: {success_count} | 失败: {max(0, failed_count)}")
    if target_num > 0:
        print(f"  成功率: {success_count / target_num * 100:.1f}%")
    print(f"  本轮耗时: {wall_s:.2f}秒")
    if server_times_ms:
        server_stats = latency_stats(server_times_ms, "server")
        print(
            f"  服务端创建耗时（server_ms，剔除客户端开销）avg: {server_stats['server_avg_ms']:.0f}ms | "
            f"P50: {server_stats['server_p50_ms']:.0f}ms | "
            f"P95: {server_stats['server_p95_ms']:.0f}ms | "
            f"样本: {len(server_times_ms)}/{success_count}"
        )
    if server_batch_span_ms is not None:
        print(f"  服务端整批跨度（最早请求 → 最晚 startedAt）: {server_batch_span_ms:.0f}ms")

    return {
        "target": target_num,
        "success": success_count,
        "failed": max(0, failed_count),
        "wall_ms": wall_s * 1000,
        "create_times_ms": create_times_ms,
        "server_times_ms": server_times_ms,
        "server_batch_span_ms": server_batch_span_ms,
        "errors": errors,
        "instances": instances,
        "results": results,
    }


def snapshot_one(sandbox: Any) -> TimedResult:
    """通过 SDK（e2b_sdk_compat.create_snapshot）打一次快照并计时。

    返回与 REST 路径相同的 TimedResult（data 规整为 {"snapshotID": ...}），
    便于与既有调用方和清理逻辑兼容。
    """
    from ..e2b_sdk_compat import create_snapshot as sdk_create_snapshot

    start = time.perf_counter()
    try:
        snap = sdk_create_snapshot(sandbox)
        latency_ms = (time.perf_counter() - start) * 1000
    except Exception as exc:
        return TimedResult(
            ok=False,
            latency_ms=(time.perf_counter() - start) * 1000,
            error=f"{type(exc).__name__}: {exc}"[:500],
        )
    snapshot_id = None
    for field in ("snapshot_id", "snapshotID", "snapshotId", "id"):
        value = getattr(snap, field, None) if not isinstance(snap, dict) else snap.get(field)
        if isinstance(value, str) and value:
            snapshot_id = value
            break
    return TimedResult(
        ok=True,
        latency_ms=latency_ms,
        status=201,
        data={"snapshotID": snapshot_id} if snapshot_id else None,
    )


def destroy_all(
    ctx: BenchContext,
    instances: list[Any],
    *,
    concurrency: int = DESTROY_CONCURRENCY,
) -> dict[str, Any]:
    """并发销毁一批存活沙箱实例（串行 kill 在数百沙箱时明显卡顿），统计每个沙箱的销毁耗时。

    销毁成功的 sandbox_id 从 ctx.created_ids 移除；返回销毁统计与耗时样本。
    """
    if not instances:
        return {"destroyed": 0, "failed": 0, "wall_ms": 0.0, "kill_times_ms": []}
    workers = max(1, min(concurrency, len(instances)))
    print(f"\n🧹 开始销毁所有沙箱（共 {len(instances)} 个，并发 {workers}）...")
    destroyed = 0
    failed = 0
    done = 0
    kill_times_ms: list[float] = []
    lock = threading.Lock()

    def _kill(sbx: Any) -> None:
        nonlocal destroyed, failed, done
        start = time.perf_counter()
        try:
            sbx.kill()
            elapsed_ms = (time.perf_counter() - start) * 1000
            with lock:
                destroyed += 1
                kill_times_ms.append(elapsed_ms)
            with ctx._lock:
                if sbx.sandbox_id in ctx.created_ids:
                    ctx.created_ids.remove(sbx.sandbox_id)
        except Exception as exc:
            with lock:
                failed += 1
            print(f"  [销毁失败] 沙箱ID {sbx.sandbox_id[:8]}... | 原因: {str(exc)[:50]}")
        with lock:
            done += 1
            current = done
        if current % 50 == 0 or current == len(instances):
            print(f"  已销毁 {current}/{len(instances)} 个沙箱...")

    wall_start = time.perf_counter()
    with ThreadPoolExecutor(max_workers=workers) as executor:
        list(executor.map(_kill, instances))
    wall_ms = (time.perf_counter() - wall_start) * 1000
    print("\n【销毁结果】")
    print(f"  总计销毁成功: {destroyed} | 销毁失败: {failed} | 耗时: {wall_ms / 1000:.2f}秒")
    if kill_times_ms:
        stats = latency_stats(kill_times_ms)
        print(
            f"  单沙箱销毁耗时 avg: {stats['avg_ms']:.0f}ms | P50: {stats['p50_ms']:.0f}ms | "
            f"P90: {stats['p90_ms']:.0f}ms | P95: {stats['p95_ms']:.0f}ms | max: {stats['max_ms']:.0f}ms"
        )
    return {
        "destroyed": destroyed,
        "failed": failed,
        "wall_ms": wall_ms,
        "kill_times_ms": kill_times_ms,
    }
