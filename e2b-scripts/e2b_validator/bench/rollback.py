"""bench rollback: checkpoint + restore-to-own-checkpoint round trip per sandbox."""

from __future__ import annotations

import argparse
import time
from typing import Any

from ..e2b_common import positive_int, print_json
from . import config as bench_config
from . import report as bench_report
from . import sdk_engine
from .client import server_batch_span_ms, server_ms_samples
from .common import (
    BenchContext,
    add_common_arguments,
    add_template_argument,
    base_result,
    build_context,
    cleanup_created,
    collect_environment,
    drain_notes,
    delete_snapshot,
    finish_result,
    guarded,
    kill_ids,
    pre_tier_settle,
    ensure_clean_slate,
    merge_tier_results,
    run_concurrent,
)
from .snapshot_concurrency import _snapshot_id
from .stats import timing_stats, wall_stats


def register(subparsers) -> None:
    parser = subparsers.add_parser(
        "rollback",
        help="沙箱各自打 checkpoint 并恢复（KASandbox 只能回滚到自己创建的 checkpoint）",
    )
    parser.add_argument("-c", "--concurrency", type=positive_int, help="并发沙箱数（覆盖配置，单档）")
    parser.add_argument("-n", "--rounds", type=positive_int, help="正式测量轮数（覆盖配置，单档）")
    parser.add_argument("-w", "--warmup", type=int, help="热身轮数，结果丢弃（默认取 global.warmup）")
    add_template_argument(parser)
    add_common_arguments(parser)
    parser.add_argument("-o", "--output", help="JSON 报告输出路径")
    parser.add_argument("--sandbox-timeout", type=positive_int, help="沙箱生命周期秒数")
    parser.set_defaults(handler=guarded(execute))


def run(
    ctx: BenchContext,
    *,
    concurrency: int,
    rounds: int,
    warmup: int,
    pre_wait: float = 0,
) -> dict:
    params = {"concurrency": concurrency, "rounds": rounds, "warmup": warmup, "pre_wait": pre_wait}
    result = base_result("rollback", ctx, params)
    pre_tier_settle(ctx, f"rollback-c{concurrency}", pre_wait)
    source_ids: list[str] = []
    source_instances: list[Any] = []
    try:
        for index in range(concurrency):
            # SDK 创建路径（与 max_test 脚本一致）
            created = sdk_engine.create_one(ctx.template, index)
            if not created["ok"] or not created["sandbox_id"]:
                raise RuntimeError(f"无法创建测试沙箱: {created['error']}")
            ctx.track(created["sandbox_id"])
            source_ids.append(created["sandbox_id"])
            source_instances.append(created["instance"])

        walls: list[float] = []
        server_times: list[float] = []
        server_spans: list[float] = []
        total_ops = 0
        failed_ops = 0
        checkpoint_times: list[float] = []
        restore_times: list[float] = []

        def _rollback(index: int):
            """一次 rollback = 自身 create_snapshot 打点 + 基于该 checkpoint 恢复；清理在本轮计时之后进行。"""
            started = time.perf_counter()
            checkpoint = sdk_engine.snapshot_one(source_instances[index])
            checkpoint.extra["started"] = started
            checkpoint.extra["finished"] = started + checkpoint.latency_ms / 1000
            if not checkpoint.ok:
                return checkpoint
            snapshot_id = _snapshot_id(checkpoint.data)
            restore_started = time.perf_counter()
            restored = ctx.client.create_timed(
                snapshot_id,
                timeout=ctx.sandbox_timeout,
                metadata=ctx.metadata,
            )
            # 恢复返回之后 create_timed 还会回读 startedAt，不计入
            restored.extra["started"] = started
            restored.extra["finished"] = restore_started + restored.latency_ms / 1000
            restored.extra["snapshot_id"] = snapshot_id
            combined = checkpoint.latency_ms + restored.latency_ms
            restored.extra["checkpoint_ms"] = checkpoint.latency_ms
            restored.extra["restore_ms"] = restored.latency_ms
            restored.latency_ms = combined
            ctx.track(restored.sandbox_id if restored.ok else None)
            return restored

        def _clean_round(results: list[Any]) -> None:
            restored_ids = [item.sandbox_id for item in results if item.ok and item.sandbox_id]
            kill_ids(ctx.client, restored_ids)
            with ctx._lock:
                ctx.created_ids = [sid for sid in ctx.created_ids if sid not in set(restored_ids)]
            for item in results:
                snapshot_id = item.extra.get("snapshot_id")
                if snapshot_id and not delete_snapshot(ctx.client, snapshot_id):
                    ctx.note(f"checkpoint {snapshot_id} 删除失败")

        for round_index in range(max(0, warmup) + rounds):
            measured = round_index >= max(0, warmup)
            results, _ = run_concurrent(_rollback, len(source_ids), concurrency)
            _clean_round(results)
            if measured:
                # 整批耗时：最早一个开始打 checkpoint → 最晚一个恢复返回
                walls.append(
                    (max(item.extra["finished"] for item in results) - min(item.extra["started"] for item in results))
                    * 1000
                )
                checkpoint_times.extend(item.extra["checkpoint_ms"] for item in results if item.ok)
                restore_times.extend(item.extra["restore_ms"] for item in results if item.ok)
                server_times.extend(server_ms_samples(results))
                span = server_batch_span_ms(results)
                if span is not None:
                    server_spans.append(span)
                total_ops += len(results)
                failed_ops += sum(1 for item in results if not item.ok)

        metrics = wall_stats(walls, unit_count=concurrency)
        if server_times:
            # server_*：服务端真值口径（restore 的 startedAt - 请求发出时刻），剔除客户端 Python 开销
            metrics.update(sdk_engine.latency_stats(server_times, "server"))
            metrics["server_samples"] = len(server_times)
        if server_spans:
            # 整批服务端跨度：最早恢复请求发出 → 最晚 startedAt（多轮取均值）
            metrics["server_batch_span_ms"] = round(sum(server_spans) / len(server_spans), 1)
        success_rate = round((total_ops - failed_ops) * 100 / total_ops, 2) if total_ops else None
        result["tiers"] = [{
            "concurrency": concurrency,
            "metrics": metrics,
            "checkpoint": timing_stats(checkpoint_times),
            "restore": timing_stats(restore_times),
            "success_rate": success_rate,
        }]
        if failed_ops:
            result["status"] = "failed"
            result["error"] = f"{failed_ops}/{total_ops} 次 rollback 失败"
    except Exception as exc:
        result["status"] = "failed"
        result["error"] = str(exc)[-500:]
    finally:
        outcomes = kill_ids(ctx.client, source_ids)
        with ctx._lock:
            dropped = set(source_ids)
            ctx.created_ids = [sid for sid in ctx.created_ids if sid not in dropped]
        if outcomes.get("failed"):
            ctx.note(f"源沙箱清理存在失败：{outcomes}")
    return finish_result(result, ctx)


def execute(args: argparse.Namespace) -> int:
    cfg = bench_config.load(args.config)
    template = bench_config.resolve_template(args.template, cfg)
    ctx = build_context(
        template=template,
        result_root=bench_config.resolve_result_root(cfg),
        netns_growth_threshold=int(bench_config.global_param(cfg, "netns_growth_threshold")),
        sandbox_timeout=args.sandbox_timeout or int(bench_config.global_param(cfg, "sandbox_timeout")),
    )
    warmup = args.warmup if args.warmup is not None else int(bench_config.global_param(cfg, "warmup"))
    cli_tier = None
    if args.concurrency or args.rounds:
        cli_tier = {"concurrency": args.concurrency or 5, "rounds": args.rounds or 5}
    tiers = bench_config.tiers_for(cfg, "rollback", cli_tier)
    tier_results = []
    for tier in tiers:
        tier_results.append(
            run(
                ctx,
                concurrency=int(tier["concurrency"]),
                rounds=int(tier["rounds"]),
                warmup=warmup,
                pre_wait=float(tier.get("pre_wait", 0)),
            )
        )
        ensure_clean_slate(ctx, f"rollback-c{tier['concurrency']}")
    result = merge_tier_results("rollback", tier_results)
    drain_notes(ctx, result)
    cleanup_created(ctx)
    environment = collect_environment(ctx.client, ctx.template, template_source=ctx.template_source)
    json_path = bench_report.write_bench_json(ctx.result_dir, "rollback", result)
    if args.output:
        import shutil

        shutil.copyfile(json_path, args.output)
    bench_report.write_report(ctx.result_dir, [result], environment, ctx.run_id)
    print_json({"result_dir": str(ctx.result_dir), "tiers": result["tiers"]})
    return 0 if result["status"] == "ok" else 1
