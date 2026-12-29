"""bench checkpoint: repeated checkpoints of the same running sandboxes, and how long the source stops answering."""

from __future__ import annotations

import argparse
import time
from typing import Any

from ..e2b_common import positive_int, print_json
from . import config as bench_config
from . import report as bench_report
from . import sdk_engine
from .common import (
    BenchContext,
    add_common_arguments,
    add_template_argument,
    base_result,
    build_context,
    cleanup_created,
    collect_environment,
    connect_sdk,
    delete_snapshot,
    drain_notes,
    ensure_clean_slate,
    finish_result,
    guarded,
    kill_ids,
    merge_tier_results,
    pre_tier_settle,
    run_concurrent,
    run_in_sandbox,
)
from .probe import InterruptionProbe
from .snapshot_concurrency import _snapshot_id
from .stats import timing_stats, wall_stats

DIRTY_DIR = "/mnt/bench-checkpoint"


def register(subparsers) -> None:
    parser = subparsers.add_parser("checkpoint", help="对同一批运行中的沙箱连续打 checkpoint，测单次、整批耗时与源沙箱中断时间")
    parser.add_argument("-c", "--concurrency", type=positive_int, help="同时打 checkpoint 的沙箱数（覆盖配置，单档）")
    parser.add_argument("-n", "--rounds", type=positive_int, help="对同一批沙箱连续打的次数（覆盖配置，单档）")
    parser.add_argument("-d", "--dirty-mb", type=int, help="每次打之前在沙箱内改写的内存量 MB（覆盖配置，单档）")
    parser.add_argument("-w", "--warmup", type=int, help="热身轮数，用另一批沙箱，结果丢弃（默认取 global.warmup）")
    add_template_argument(parser)
    add_common_arguments(parser)
    parser.add_argument("-o", "--output", help="JSON 报告输出路径")
    parser.add_argument("--sandbox-timeout", type=positive_int, help="沙箱生命周期秒数")
    parser.set_defaults(handler=guarded(execute))


def _create_sources(ctx: BenchContext, count: int, dirty_mb: int) -> list[Any]:
    instances = []
    try:
        for index in range(count):
            # SDK 创建路径（与其他测试项一致）
            created = sdk_engine.create_one(ctx.template, index, timeout=ctx.sandbox_timeout)
            if not created["ok"] or not created["sandbox_id"]:
                raise RuntimeError(f"无法创建测试沙箱: {created['error']}")
            ctx.track(created["sandbox_id"])
            instances.append(created["instance"])
            if dirty_mb > 0:
                run_in_sandbox(
                    connect_sdk(created["sandbox_id"], timeout=ctx.sandbox_timeout),
                    f"mkdir -p {DIRTY_DIR} && mount -t tmpfs -o size={dirty_mb + 16}m tmpfs {DIRTY_DIR}",
                )
    except Exception:
        # 创建到一半失败时先回收已建的沙箱，否则它们要到整轮结束才被清理
        _kill_sources(ctx, instances)
        raise
    return instances


def _kill_sources(ctx: BenchContext, instances: list[Any]) -> None:
    sandbox_ids = [instance.sandbox_id for instance in instances]
    kill_ids(ctx.client, sandbox_ids)
    with ctx._lock:
        ctx.created_ids = [sid for sid in ctx.created_ids if sid not in set(sandbox_ids)]


def _round(ctx: BenchContext, instances: list[Any], dirty_mb: int, *, probe: bool) -> dict[str, Any]:
    """一轮：各沙箱先改写内存，再同时打一次 checkpoint；第一个沙箱同时被外部轮询以测中断时间。"""
    if dirty_mb > 0:
        for instance in instances:
            # 每轮重新连接：上一次 checkpoint 之前的连接已经失效
            run_in_sandbox(
                connect_sdk(instance.sandbox_id, timeout=ctx.sandbox_timeout),
                f"dd if=/dev/urandom of={DIRTY_DIR}/data bs=1M count={dirty_mb} conv=notrunc status=none",
            )
    spans: list[tuple[float, float]] = [(0.0, 0.0)] * len(instances)

    def _one(index: int):
        started = time.monotonic()
        result = sdk_engine.snapshot_one(instances[index])
        spans[index] = (started, time.monotonic())
        return result

    if not probe:
        results, wall_ms = run_concurrent(_one, len(instances), len(instances))
        return {"results": results, "wall_ms": wall_ms, "gap_ms": None, "typical_ms": None, "probe_error": None}
    with InterruptionProbe(instances[0].sandbox_id) as prober:
        results, wall_ms = run_concurrent(_one, len(instances), len(instances))
    return {
        "results": results,
        "wall_ms": wall_ms,
        "gap_ms": prober.gap_ms(*spans[0]) if results[0].ok else None,
        "typical_ms": prober.typical_ms(spans[0][0]),
        "probe_error": prober.error,
    }


def run(
    ctx: BenchContext,
    *,
    concurrency: int,
    rounds: int,
    dirty_mb: int = 0,
    warmup: int = 0,
    pre_wait: float = 0,
) -> dict:
    params = {
        "concurrency": concurrency, "rounds": rounds, "dirty_mb": dirty_mb, "warmup": warmup, "pre_wait": pre_wait,
    }
    result = base_result("checkpoint", ctx, params)
    pre_tier_settle(ctx, f"checkpoint-c{concurrency}-d{dirty_mb}", pre_wait)
    instances: list[Any] = []
    snapshot_ids: list[str] = []

    def _keep(results: list[Any]) -> None:
        snapshot_ids.extend(value for value in (_snapshot_id(item.data) for item in results if item.ok) if value)

    try:
        if warmup > 0:
            # 热身用另一批沙箱，正式测量的第 1 次仍是该沙箱的首次 checkpoint
            instances = _create_sources(ctx, concurrency, dirty_mb)
            for _ in range(warmup):
                _keep(_round(ctx, instances, dirty_mb, probe=False)["results"])
            _kill_sources(ctx, instances)
        instances = _create_sources(ctx, concurrency, dirty_mb)
        walls: list[float] = []
        per_round: list[list[float]] = []
        gaps: list[float] = []
        typical: list[float] = []
        errors: list[str] = []
        attempted = 0
        for _ in range(rounds):
            measured = _round(ctx, instances, dirty_mb, probe=True)
            _keep(measured["results"])
            walls.append(measured["wall_ms"])
            per_round.append([item.latency_ms for item in measured["results"] if item.ok])
            attempted += len(measured["results"])
            errors += [str(item.error) for item in measured["results"] if not item.ok]
            if measured["gap_ms"] is not None:
                gaps.append(measured["gap_ms"])
            elif measured["probe_error"]:
                ctx.note(f"中断时间未测到：{measured['probe_error']}")
            if measured["typical_ms"] is not None:
                typical.append(measured["typical_ms"])
        samples = [value for values in per_round for value in values]
        later = [value for values in per_round[1:] for value in values]
        result["tiers"] = [{
            "concurrency": concurrency,
            "dirty_mb": dirty_mb,
            "metrics": wall_stats(walls, unit_count=concurrency),
            "checkpoint": timing_stats(samples, attempted=attempted),
            "first": timing_stats(per_round[0]),
            "later": timing_stats(later),
            "round_avg_ms": [round(sum(v) / len(v), 1) if v else None for v in per_round],
            "interruption": timing_stats(gaps),
            "probe_interval_ms": round(sum(typical) / len(typical), 1) if typical else None,
            "success_rate": round((attempted - len(errors)) * 100 / attempted, 2) if attempted else None,
        }]
        if len(gaps) < rounds:
            ctx.note(f"{rounds} 次中有 {rounds - len(gaps)} 次没有测到源沙箱的中断时间")
        if errors:
            result["status"] = "failed"
            result["error"] = f"{len(errors)}/{attempted} 次 checkpoint 失败：{errors[0]}"[:500]
    except Exception as exc:
        result["status"] = "failed"
        result["error"] = f"{type(exc).__name__}: {exc}"[-500:]
    finally:
        if instances:
            _kill_sources(ctx, instances)
        for snapshot_id in snapshot_ids:
            if not delete_snapshot(ctx.client, snapshot_id):
                ctx.note(f"checkpoint {snapshot_id} 删除失败")
    result.setdefault("tiers", [])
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
    if args.concurrency or args.rounds or args.dirty_mb is not None:
        cli_tier = {"concurrency": args.concurrency or 1, "rounds": args.rounds or 5, "dirty_mb": args.dirty_mb or 0}
    tier_results = []
    for tier in bench_config.tiers_for(cfg, "checkpoint", cli_tier):
        tier_results.append(
            run(
                ctx,
                concurrency=int(tier["concurrency"]),
                rounds=int(tier["rounds"]),
                dirty_mb=int(tier.get("dirty_mb", 0)),
                warmup=warmup,
                pre_wait=float(tier.get("pre_wait", 0)),
            )
        )
        ensure_clean_slate(ctx, f"checkpoint-c{tier['concurrency']}")
    result = merge_tier_results("checkpoint", tier_results)
    drain_notes(ctx, result)
    cleanup_created(ctx)
    environment = collect_environment(ctx.client, ctx.template, template_source=ctx.template_source)
    json_path = bench_report.write_bench_json(ctx.result_dir, "checkpoint", result)
    if args.output:
        import shutil

        shutil.copyfile(json_path, args.output)
    bench_report.write_report(ctx.result_dir, [result], environment, ctx.run_id)
    print_json({"result_dir": str(ctx.result_dir), "tiers": result["tiers"]})
    return 0 if result["status"] == "ok" else 1
