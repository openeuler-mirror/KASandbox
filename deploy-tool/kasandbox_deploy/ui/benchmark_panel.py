"""Benchmark page: create N sandboxes concurrently and watch them tile by tile."""

from __future__ import annotations

import json
import shutil
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path

from ..core.errors import CliError
from ..core.fs import atomic_write
from ..core.paths import state_dir
from ..engine.benchmark import (
    BenchmarkRun,
    BenchSnapshot,
    live_sandbox_ids,
    pick_template,
)
from ..engine.latency import LatencyJob, latency_stats
from ..style import box, brand_header, fit, paint, pad as style_pad, section_title, visible_width
from ..translations import tr
from .loop import alternate_screen, draw_frame, read_single_key
from .meters import load_meters
from .sandbox_panel import MONITOR_STACKS
from .view import page_frame

POLL_SECONDS = 1.0
#: Page width cap (columns), matching the home page.
BENCHMARK_MAX_WIDTH = 100
#: At most 48 squares per row; add a gap every 8 columns and every 4 rows.
GRID_COLUMNS = 48
COLUMN_GROUP = 8
ROW_GROUP = 4
COLUMN_GAP = 2
ROW_GAP_LINES = 2
LABEL_WIDTH = 9

COUNT_PRESETS = (128, 256, 512)
#: Cube offers one batch size; larger batches usually hit quota.
CUBE_COUNT_PRESETS = (128,)
#: AgentENV offers 32 concurrent creations
#: (each spawns an ``aenv start``).
AGENTENV_COUNT_PRESETS = (32,)
#: Benchmark runs the three real backends (ALL is aggregate only).
STACKS = [name for name in MONITOR_STACKS if name != "all"]

_GLYPH = {
    "creating": "□",  # Unfilled: not ready yet
    "destroying": "▢",  # Being destroyed
    "ready": "■",
    "failed": "■",
}
_COLOR = {
    "creating": 244,
    "destroying": 250,
    "ready": 46,
    "failed": 196,
}
#: Internal "starting" state is shown as "creating".
_STATE_ALIAS = {"starting": "creating"}


def _display_state(state: str) -> str:
    return _STATE_ALIAS.get(state, state)


# ---------------------------------------------------------------- grid ----
def _painted_cells(snap: BenchSnapshot) -> list[str]:
    cells = []
    for item in snap.items:
        state = _display_state(item.state)
        cells.append(
            paint(_GLYPH[state], _COLOR[state], bold=state == "ready")
        )
    return cells


def _row_width(count: int) -> int:
    if count <= 0:
        return 0
    boundaries = (count - 1) // COLUMN_GROUP
    return count + (count - 1) + boundaries * COLUMN_GAP


def _fits(columns: int, width: int) -> bool:
    if columns <= 0:
        return False
    return _row_width(columns) <= width


def _columns_per_row(width: int) -> int:
    """Prefer 48 per row; step down in multiples of 8 when the width is insufficient."""

    for columns in range(GRID_COLUMNS, 0, -COLUMN_GROUP):
        if _fits(columns, width):
            return columns
    return max(1, width // 2)


def _row_string(cells: list[str]) -> str:
    """One column between squares, plus ``COLUMN_GAP`` extra every 8 squares."""

    count = len(cells)
    if count == 0:
        return ""
    pieces = [cells[0]]
    for index in range(1, count):
        gap = 1 if index % COLUMN_GROUP else 1 + COLUMN_GAP
        pieces.append(" " * gap)
        pieces.append(cells[index])
    return "".join(pieces)


def grid_squares(snap: BenchSnapshot, width: int = 100) -> list[str]:
    """Row/column grid: at most 48 squares per row, with zero-padded ranges."""

    cells = _painted_cells(snap)
    if not cells:
        return [paint(tr("（未开始）", "(not started)"), 244)]
    inner = max(8, width - 4)
    label_width = LABEL_WIDTH
    columns = _columns_per_row(max(8, inner - label_width))
    full_width = label_width + _row_width(columns)
    pad = " " * max(0, (inner - full_width) // 2)

    lines: list[str] = []

    if snap.stack == "all":
        # Group by backend; square numbering stays continuous.
        order = ("e2b", "cube", "agentenv")
        groups: list[tuple[str, list[str]]] = []
        for name in order:
            group = [
                cell
                for cell, item in zip(cells, snap.items)
                if (item.backend or "") == name
            ]
            if group:
                groups.append((name, group))
        others = [
            cell
            for cell, item in zip(cells, snap.items)
            if (item.backend or "") not in order
        ]
        if others:
            groups.append(("other", others))

        cursor = 0
        for name, group in groups:
            title = {
                "e2b": "E2B",
                "cube": "CUBE",
                "agentenv": "AGENTENV",
                "other": tr("其他", "OTHER"),
            }.get(name, name.upper())
            rule = paint("─" * max(4, (inner - len(title) - 4) // 2), 238)
            lines.append(pad + rule + paint(f" {title} ({len(group)}) ", 51, bold=True) + rule)
            rows = [
                (cursor + start, group[start : start + columns])
                for start in range(0, len(group), columns)
            ]
            for index, (start, chunk) in enumerate(rows):
                label = f"{start + 1:03d}-{start + len(chunk):03d}"
                lines.append(pad + label.ljust(label_width) + _row_string(chunk))
                if (index + 1) % ROW_GROUP == 0 and index + 1 < len(rows):
                    lines.extend([""] * ROW_GAP_LINES)
            cursor += len(group)
        return lines or [paint(tr("（未开始）", "(not started)"), 244)]

    rows = [
        (start, cells[start : start + columns])
        for start in range(0, len(cells), columns)
    ]
    for index, (start, chunk) in enumerate(rows):
        label = f"{start + 1:03d}-{start + len(chunk):03d}"
        lines.append(pad + label.ljust(label_width) + _row_string(chunk))
        if (index + 1) % ROW_GROUP == 0 and index + 1 < len(rows):
            lines.extend([""] * ROW_GAP_LINES)
    return lines


# ------------------------------------------------------------ test items ----
LATENCY_SERIAL_ROUNDS = 100
LATENCY_CONCURRENT_WORKERS = 100
LATENCY_CONCURRENT_ROUNDS = 5


@dataclass(frozen=True)
class TestItem:
    """Executable test item: burst creation, latency, or view-only."""

    key: str
    label: str
    kind: str            # burst / latency / view
    count: int = 0
    scenario: str = ""   # latency: serial / concurrent


#: Placeholder for missing results.
DASH = "\u2014"
#: Result table label/value column widths.
LABEL_COLUMN = 24
VALUE_COLUMN = 11

#: Per-backend test results: stack → item key → {avg, p50, p95, n, max, errors}
#: Persisted to disk so results survive a TUI restart.
_RESULTS: dict[str, dict[str, dict[str, float]]] = {}
_RESULTS_LOADED = False


def _results_path() -> Path:
    return state_dir() / "benchmark-results.json"


def _load_results() -> None:
    """Restore the previous results from disk on first access (treat corrupt data as empty)."""

    global _RESULTS_LOADED
    if _RESULTS_LOADED:
        return
    _RESULTS_LOADED = True
    try:
        payload = json.loads(_results_path().read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return
    if not isinstance(payload, dict):
        return
    for stack, rows in payload.items():
        if isinstance(rows, dict):
            _RESULTS[str(stack)] = {
                str(key): {k: float(v) for k, v in row.items() if isinstance(v, (int, float))}
                for key, row in rows.items()
                if isinstance(row, dict)
            }


def _save_results() -> str:
    """Persist results atomically; return a translated error message on failure."""

    try:
        atomic_write(_results_path(), json.dumps(_RESULTS, ensure_ascii=False))
    except OSError as exc:
        return tr(f"结果写入失败：{exc}", f"Could not save results: {exc}")
    return ""


def _results_for(stack: str) -> dict[str, dict[str, float]]:
    _load_results()
    return _RESULTS.setdefault(stack, {})


def _store_results(stack: str, key: str, stats: dict[str, float | None]) -> str:
    _results_for(stack)[key] = {k: v for k, v in stats.items() if v is not None}
    return _save_results()


def _clear_result(stack: str, key: str) -> str:
    """Drop a stale result before a rerun and persist the cleared table."""

    _results_for(stack).pop(key, None)
    return _save_results()


def _items_for(stack: str, leftovers: list[str] | None = None) -> list[TestItem]:
    """Test items: leftover sandboxes first, then latency and burst tests."""

    if leftovers is None:
        leftovers = live_sandbox_ids(stack)
    items: list[TestItem] = []
    if leftovers:
        items.append(TestItem("view", tr("仅查看", "VIEW ONLY"), "view"))
    if stack == "e2b":
        items.append(
            TestItem(
                "serial",
                tr(f"串行 1x{LATENCY_SERIAL_ROUNDS}", f"SERIAL 1x{LATENCY_SERIAL_ROUNDS}"),
                "latency",
                scenario="serial",
            )
        )
        items.append(
            TestItem(
                "concurrent",
                tr(f"并发 {LATENCY_CONCURRENT_WORKERS}x{LATENCY_CONCURRENT_ROUNDS}",
                   f"CONCURRENT {LATENCY_CONCURRENT_WORKERS}x{LATENCY_CONCURRENT_ROUNDS}"),
                "latency",
                scenario="concurrent",
            )
        )
    if stack == "agentenv":
        # HTTP API and aenv CLI paths are measured separately, one result row each.
        items.append(TestItem("http", tr("延迟 HTTP", "LATENCY HTTP"), "latency", scenario="http"))
        items.append(TestItem("cli", tr("延迟 CLI", "LATENCY CLI"), "latency", scenario="cli"))
    if stack == "cube":
        # CRI and native are independent items so each can be run alone.
        items.append(TestItem("cri", tr("延迟 CRI", "LATENCY CRI"), "latency", scenario="cri"))
        items.append(TestItem("native", tr("延迟 NATIVE", "LATENCY NATIVE"), "latency", scenario="native"))
        items.append(TestItem("cri-c50", tr("延迟 CRI 50/50 x8", "LATENCY CRI 50/50 x8"), "latency", scenario="cri-c50"))
        items.append(
            TestItem(
                "native-c50",
                tr("延迟 NATIVE 50/50 x8", "LATENCY NATIVE 50/50 x8"),
                "latency",
                scenario="native-c50",
            )
        )
    if stack in ("cube", "e2b", "agentenv"):
        presets = {
            "agentenv": AGENTENV_COUNT_PRESETS,
            "cube": CUBE_COUNT_PRESETS,
        }.get(stack, COUNT_PRESETS)
        items.extend(
            TestItem(f"burst-{count}", tr(f"批量 {count}", f"BURST {count}"), "burst", count=count)
            for count in presets
        )
    return items


def _selector_line(items: list[TestItem], index: int, progress: str = "") -> str:
    item = items[index % len(items)]
    line = "\u203a " + paint(item.label, 231, bold=True)
    if progress:
        line += "   " + paint(progress, 226, bold=True)
    return line


#: Indent for level results below path names.
LEVEL_INDENT = "  "


def _cube_tiers(stats: dict[str, float]) -> list[int]:
    """Tier indexes in Cube results (keys like ``t0_c``)."""

    indexes: list[int] = []
    for key in stats:
        if key.startswith("t") and key.endswith("_c"):
            try:
                indexes.append(int(key[1:-2]))
            except ValueError:
                continue
    return sorted(indexes)


def _cube_rows(stats: dict[str, float]) -> list[str]:
    """One row per measured Cube tier (single-path CRI or NATIVE)."""

    rows: list[str] = []
    for index in _cube_tiers(stats):
        # Pad the concurrency count to 2 chars so "n=" aligns.
        label = (
            f"  c={int(stats[f't{index}_c']):<2} "
            f"n={int(stats[f't{index}_n'])}"
        )
        rounds = int(stats.get(f"t{index}_rounds") or 1)
        if rounds > 1:
            label += f" x{rounds}"
        present = [
            path
            for path in ("cri", "native")
            if stats.get(f"t{index}_{path}_p95") is not None
        ]
        for path in present:
            name = f"{label} {path}" if len(present) > 1 else label
            rows.append(
                _result_row(
                    name,
                    [
                        _value(stats, f"t{index}_{path}_{stat}")
                        for stat in ("avg", "p50", "p95")
                    ],
                )
            )
        if not present:
            failures = sum(
                int(stats.get(f"t{index}_{path}_err") or 0)
                for path in ("cri", "native")
            )
            if failures:
                rows.append(
                    fit(label, LABEL_COLUMN)
                    + tr(f"全部失败（{failures} 次）", f"all failed ({failures}x)")
                )
                continue
        else:
            partial = sum(
                int(stats.get(f"t{index}_{path}_err") or 0) for path in present
            )
            if partial:
                rows.append(
                    fit(label, LABEL_COLUMN)
                    + tr(f"部分失败（{partial} 次）", f"partial failures ({partial}x)")
                )
    return rows


def _levels_in(stats: dict[str, float]) -> list[int]:
    """Concurrency levels present in a result dict (keys like ``c4_n``)."""

    levels: list[int] = []
    for key in stats:
        if key.startswith("c") and key.endswith("_n"):
            try:
                levels.append(int(key[1:-2]))
            except ValueError:
                continue
    return sorted(levels)


def _result_cell(text: str, width: int = VALUE_COLUMN) -> str:
    """Right-align a value cell by terminal display width."""

    text = str(text)
    return " " * max(0, width - visible_width(text)) + text


def _result_row(label: str, cells: list[str]) -> str:
    """Header and data rows share column widths."""

    return fit(label, LABEL_COLUMN) + "  ".join(
        _result_cell(cell) for cell in cells
    )


def _value(stats: dict[str, float], key: str) -> str:
    value = stats.get(key)
    if isinstance(value, (int, float)):
        return f"{value:.1f} ms"
    return DASH


def _failure_row(errors: int) -> str:
    return fit(f"{LEVEL_INDENT}{tr('失败', 'FAILED')}", LABEL_COLUMN) + tr(
        f"{errors} 次", f"{errors}x"
    )


def _result_table(
    items: list[TestItem], results: dict[str, dict[str, float]]
) -> list[str]:
    rows = [paint(_result_row(tr("测试项", "TEST ITEM"), [tr("平均", "AVG"), "P50", "P95"]), 244)]
    for item in items:
        if item.kind == "view":
            continue
        stats = results.get(item.key) or {}
        cube_tiers = _cube_tiers(stats)
        if cube_tiers:
            rows.append(item.label)
            rows.extend(_cube_rows(stats))
            continue

        errors = int(stats.get("errors") or 0)
        levels = _levels_in(stats)
        if levels:
            level_samples = any(
                stats.get(f"c{level}_{prefix}{stat}") is not None
                for level in levels
                for prefix in ("", "del_")
                for stat in ("avg", "p50", "p95")
            )
            if errors and not level_samples:
                rows.append(
                    fit(item.label, LABEL_COLUMN)
                    + tr(f"失败（{errors} 次）", f"failed ({errors}x)")
                )
                continue
            # Group by concurrency level: create and delete rows for comparison.
            rows.append(item.label)
            for level in levels:
                for kind, prefix in (("create", ""), ("delete", "del_")):
                    keys = [f"c{level}_{prefix}{stat}" for stat in ("avg", "p50", "p95")]
                    if all(stats.get(key) is None for key in keys):
                        continue
                    kind_label = tr("创建", "create") if kind == "create" else tr("删除", "delete")
                    rows.append(
                        _result_row(
                            f"{LEVEL_INDENT}c={level:<2} {kind_label}",
                            [_value(stats, key) for key in keys],
                        )
                    )
            if errors:
                rows.append(_failure_row(errors))
            continue

        has_samples = any(stats.get(key) is not None for key in ("avg", "p50", "p95"))
        if errors and not has_samples:
            # Zero successful samples plus errors is a failure, not "finished".
            rows.append(
                fit(item.label, LABEL_COLUMN)
                + tr(f"失败（{errors} 次）", f"failed ({errors}x)")
            )
            continue
        rows.append(
            _result_row(item.label, [_value(stats, key) for key in ("avg", "p50", "p95")])
        )
        if errors:
            rows.append(_failure_row(errors))
        # Server/destroy stats are collected but not shown as extra rows.
        if item.kind == "latency":
            keys = [f"delete_{stat}" for stat in ("avg", "p50", "p95")]
            if any(stats.get(key) is not None for key in keys):
                rows.append(
                    _result_row(
                        f"{LEVEL_INDENT}{tr('删除', 'delete')}",
                        [_value(stats, key) for key in keys],
                    )
                )
    return rows


def _snapshot_stats(snap: BenchSnapshot, batch_start: int = 0) -> dict[str, float | None]:
    """Samples for one batch: only items whose index is at/after ``batch_start``."""

    batch = [item for item in snap.items if item.index >= batch_start]
    durations = [
        (item.created_at - item.started_at) * 1000
        for item in batch
        if item.created_at and item.started_at and item.created_at >= item.started_at
    ]
    stats: dict[str, float | None] = dict(latency_stats(durations))
    errors = sum(1 for item in batch if item.state == "failed")
    if errors:
        stats["errors"] = float(errors)
    return stats


# ------------------------------------------------------------- render ----
def _trim_optional(
    optional: list[tuple[str, str]],
    head_blocks: list[tuple[str, str]],
    max_lines: int | None,
) -> list[tuple[str, str]]:
    """Drop optional blocks by stable keys (never translated titles)."""

    included = list(optional)
    if max_lines is None:
        return included
    # On short terminals drop EVENTS, then ENVIRONMENT, then the GRID.
    drop_order = ("events", "environment", "grid")
    total = sum(len(block.splitlines()) for _, block in head_blocks + included)
    for key in drop_order:
        if total <= max_lines:
            break
        for entry in list(included):
            if entry[0] == key:
                total -= len(entry[1].splitlines())
                included.remove(entry)
                break
    return included


def render_lines(
    snap: BenchSnapshot,
    width: int = 100,
    *,
    items: list[TestItem] | None = None,
    selector_line: str | None = None,
    results: dict[str, dict[str, float]] | None = None,
    max_lines: int | None = None,
    show_grid: bool = True,
) -> list[str]:
    inner = max(20, width - 4)
    load = snap.load

    summary = (
        style_pad(tr("就绪", "READY"), 10)
        + tr(
            f"{snap.ready}  \u00b7  总数 {snap.total}  \u00b7  启动中 {snap.creating + snap.starting}  \u00b7  失败 {snap.failed}",
            f"{snap.ready}  \u00b7  TOTAL {snap.total}"
            f"  \u00b7  STARTING {snap.creating + snap.starting}  \u00b7  FAILED {snap.failed}",
        )
    )
    if snap.stack == "all":
        counts: dict[str, int] = {}
        for item in snap.items:
            key = (item.backend or "other").upper()
            counts[key] = counts.get(key, 0) + 1
        summary += "  \u00b7  " + "  ".join(f"{k} {v}" for k, v in counts.items())

    summary_lines = [summary]
    if snap.e2e_ms is not None:
        summary_lines.append(style_pad(tr("耗时", "ELAPSED"), 10) + f"{snap.e2e_ms / 1000:.2f}s")
    summary_lines.append("")
    summary_lines.extend(_result_table(items or [], results or {}))

    env = load_meters(load, width=16) if load is not None else [paint(tr("（无数据）", "(no data)"), 244)]
    tiles = grid_squares(snap, width)

    columns = _columns_per_row(max(8, inner - LABEL_WIDTH))
    full_width = LABEL_WIDTH + _row_width(columns)
    pad = " " * max(0, (inner - full_width) // 2)
    legend = (
        paint("\u25a0", 46) + paint(tr(" 就绪  ", " ready  "), 244)
        + paint("\u25a1", 244) + paint(tr(" 创建中  ", " creating  "), 244)
        + paint("\u25a0", 196) + paint(tr(" 失败", " failed"), 244)
    )
    body = [""] + tiles + ["", pad + legend]

    event_lines = list(snap.events[-6:]) or [paint(tr("（无事件）", "(no events)"), 244)]
    # Fixed keys (not translated titles) so short-terminal trimming works in
    # both Chinese and English.
    optional: list[tuple[str, str]] = [
        ("environment", box(tr("环境", "ENVIRONMENT"), env, width))
    ]
    if show_grid:
        optional.append(("grid", box(tr("沙箱网格", "SANDBOX GRID"), body, width)))
    optional.append(("events", box(tr("事件", "EVENTS"), event_lines, width)))
    head_blocks: list[tuple[str, str]] = []
    if selector_line is not None:
        head_blocks.append((tr("测试项", "TEST ITEM"), box(tr("测试项", "TEST ITEM"), [selector_line], width)))
    head_blocks.append((tr("概览", "SUMMARY"), box(tr("概览", "SUMMARY"), summary_lines, width)))

    included = _trim_optional(optional, head_blocks, max_lines)

    lines: list[str] = []
    for _, block in head_blocks + included:
        lines.extend(block.splitlines())
    return lines


def _frame_lines(
    snap: BenchSnapshot,
    stack: str,
    width: int,
    rows: int,
    *,
    columns: int | None = None,
    items: list[TestItem] | None = None,
    selector_line: str | None = None,
    results: dict[str, dict[str, float]] | None = None,
    show_grid: bool = True,
    note: str = "",
    clock: str | None = None,
) -> list[str]:
    """Assemble a full frame as lines through the shared page frame."""

    title = f"{tr('基准测试', 'BENCHMARK')} / {stack.upper()}"
    header = [
        *brand_header(width, rows),
        section_title(tr("基准测试", "BENCHMARK"), stack.upper(), width),
    ]
    budget = max(6, rows - len(header) - 2)   # Reserve the footer and one spare line
    body = list(
        render_lines(
            snap,
            width,
            items=items,
            selector_line=selector_line,
            results=results,
            max_lines=budget,
            show_grid=show_grid,
        )
    )
    default_hint = tr(
        "\u2190\u2192 选择项  Tab 切换沙箱  Enter 运行  D 清理  Q 返回 ",
        "\u2190\u2192 Item  Tab Switch sandbox  Enter Run  D Destroy  Q Back ",
    )
    short_hint = "\u2190\u2192  Enter  Tab  D  Q "
    # A caller note (error/confirmation) is the only footer hint so a long
    # message is truncated, never replaced by the generic shortcuts.
    hints = (note,) if note else (default_hint, short_hint)
    return page_frame(
        title,
        body,
        hints,
        width=width,
        columns=columns,
        rows=rows,
        header=header,
        clock=clock,
    )


def _draw(
    snap: BenchSnapshot,
    stack: str,
    note: str = "",
    *,
    items: list[TestItem] | None = None,
    selector_line: str | None = None,
    results: dict[str, dict[str, float]] | None = None,
    show_grid: bool = True,
) -> None:
    columns, rows = shutil.get_terminal_size((100, 32))
    # Cap the width like the home page so wide terminals keep clear margins.
    width = max(12, min(BENCHMARK_MAX_WIDTH, columns - 2))
    frame = _frame_lines(
        snap,
        stack,
        width,
        rows,
        columns=columns,
        items=items,
        selector_line=selector_line,
        results=results,
        show_grid=show_grid,
        note=note,
    )
    # Let draw_frame center vertically; extra bottom padding would look empty.
    draw_frame(frame, rows=rows, columns=columns, tag="benchmark")


# ------------------------------------------------------------- session ----
@dataclass
class BatchInfo:
    """The burst batch currently owning a stack's result row.

    ``batch_id`` is the first ``BenchItem.index`` of this batch.  The engine's
    ``BenchItem`` lives outside the UI scope, so the UI records the batch id
    itself and filters snapshot items by index instead of mixing in samples
    from earlier batches.
    """

    item: TestItem
    batch_id: int
    recorded: bool = False


@dataclass
class LatencyState:
    """A background latency job; kept until its worker actually stops."""

    job: object
    item: TestItem
    stack: str
    thread: threading.Thread
    previous: dict[str, float] | None = None
    frozen_items: list[TestItem] = field(default_factory=list)
    frozen_index: int = 0
    cancelled: bool = False


class BenchmarkSession:
    """Own one benchmark page: snapshots, runs, latency job and key dispatch."""

    _SELECT_KEYS = {
        "left": "_move_prev",
        "h": "_move_prev",
        "H": "_move_prev",
        "right": "_move_next",
        "l": "_move_next",
        "L": "_move_next",
        "\t": "_select_next_stack",
        "": "_select_activate",
        "\r": "_select_activate",
        "\n": "_select_activate",
        "q": "_select_quit",
        "Q": "_select_quit",
        "esc": "_select_quit",
    }
    _MAIN_KEYS = {
        "left": "_move_prev",
        "h": "_move_prev",
        "H": "_move_prev",
        "right": "_move_next",
        "l": "_move_next",
        "L": "_move_next",
        "\t": "_main_next_stack",
        "": "_main_activate",
        "\r": "_main_activate",
        "\n": "_main_activate",
        "d": "_ask_destroy",
        "D": "_ask_destroy",
        "x": "_ask_destroy",
        "X": "_ask_destroy",
        "q": "_main_quit",
        "Q": "_main_quit",
        "esc": "_main_quit",
    }

    def __init__(self, default_stack: str = "cube") -> None:
        self.stack = default_stack if default_stack in STACKS else "cube"
        self.index = 0
        self.items: list[TestItem] = []
        self.snap: BenchSnapshot | None = None
        self.runs: dict[str, BenchmarkRun] = {}
        self.run_obj: BenchmarkRun | None = None
        self.latency: LatencyState | None = None
        self.batches: dict[str, BatchInfo] = {}
        self.pending_destroy = 0
        self.pending_destroy_ids: list[str] = []
        self.pending_destroy_breakdown = (0, 0, 0)
        self.notice = ""
        self.exit_after_cleanup = False
        self.phase = "select"

    # -- logging / drawing --------------------------------------------------
    def log(self, text: str) -> None:
        """Append an event to the active run through its public logger."""

        if self.run_obj is None:
            return
        logger = getattr(self.run_obj, "log", None)
        if callable(logger):
            logger(text)
        else:
            # Fallback for older engine builds; never touch the private helper.
            events = getattr(self.run_obj, "events", None)
            if isinstance(events, list):
                events.append(f"{time.strftime('%H:%M:%S')}  {text}")

    def _selection(self) -> tuple[list[TestItem], int]:
        if (
            self.phase == "select"
            and self.latency is not None
            and self.latency.frozen_items
        ):
            return list(self.latency.frozen_items), self.latency.frozen_index
        if not self.items:
            return [], 0
        return self.items, self.index % len(self.items)

    def _grid_visible(self, items: list[TestItem], index: int) -> bool:
        """Latency tests hide the SANDBOX grid (their sandboxes are not tracked there)."""

        if self.latency is not None:
            return False
        if not items:
            return True
        return items[index % len(items)].kind != "latency"

    def _destroy_note(self) -> str:
        owned, existing, failed = self.pending_destroy_breakdown
        return tr(
            f"将删除：本次创建 {owned} / 预先存在 {existing} / 失败占位 {failed}，按 Y 确认，其他键取消",
            f"Destroy: created {owned} / pre-existing {existing} / failed placeholders {failed}. "
            "Press Y to confirm, any other key cancels",
        )

    def draw(self, note: str = "") -> None:
        """Repaint the page from the current snapshot and session state."""

        items, index = self._selection()
        if not items:
            return
        snap = self.snap or BenchSnapshot(stack=self.stack)
        if not note:
            note = self._destroy_note() if self.pending_destroy else self.notice
        if self.notice and not self.pending_destroy:
            self.notice = ""
        _draw(
            snap,
            self.stack,
            note=note,
            items=items,
            selector_line=_selector_line(items, index, self._progress_text()),
            results=_results_for(self.stack),
            show_grid=self._grid_visible(items, index),
        )

    # -- setup page ---------------------------------------------------------
    def _load_setup(self, stack: str, *, index: int = 0) -> None:
        self.notice = ""
        try:
            leftovers = live_sandbox_ids(stack)
        except (CliError, OSError) as exc:
            leftovers = []
            self.notice = tr(
                f"无法连接 {stack.upper()} 后端：{exc}；按 Tab 切换后端",
                f"Cannot reach the {stack.upper()} backend: {exc}; press Tab to switch backend",
            )
        self.stack = stack
        self.items = _items_for(stack, leftovers)
        self.index = index % len(self.items) if self.items else 0
        self.snap = BenchmarkRun(stack, 0, "", existing=leftovers).snapshot()

    def _move_prev(self) -> None:
        if self.latency is not None or not self.items:
            return
        self.index = (self.index - 1) % len(self.items)

    def _move_next(self) -> None:
        if self.latency is not None or not self.items:
            return
        self.index = (self.index + 1) % len(self.items)

    def _select_next_stack(self) -> None:
        if self.latency is not None:
            return
        next_stack = STACKS[(STACKS.index(self.stack) + 1) % len(STACKS)]
        self._load_setup(next_stack)

    def _select_activate(self) -> TestItem | None:
        items, index = self._selection()
        if not items:
            return None
        item = items[index % len(items)]
        if item.kind == "latency":
            error = self._start_latency(self.stack, item, items, index)
            if error:
                self.notice = error
            return None
        return item

    def _select_quit(self) -> None:
        if self.latency is not None:
            self.cancel_latency(exit_after=True)
        else:
            self.exit_after_cleanup = True

    def select(self) -> TestItem | None:
        """Pick a burst/view item; latency items run in the background here."""

        self.phase = "select"
        self._load_setup(self.stack)
        while True:
            finished, error = self._poll_latency()
            if finished:
                if not self.exit_after_cleanup:
                    self._load_setup(self.stack, index=self.index)
                self.notice = error or ""
            if self.exit_after_cleanup and self.latency is None:
                return None
            self.draw()
            progress = self._progress_text()
            key = read_single_key(0.4 if progress else None)
            if key == "resize" or key == "timeout":
                continue
            if self.latency is not None and self.latency.cancelled:
                # Cleaning up: keep polling until the worker thread stops.
                continue
            if key is None:
                if self.latency is not None:
                    continue
                return None
            action = self._SELECT_KEYS.get(key)
            if action is None:
                continue
            result = getattr(self, action)()
            if result is not None:
                return result

    # -- run page -----------------------------------------------------------
    def begin(self, item: TestItem) -> bool:
        """Create the first BenchmarkRun for the selected item."""

        self.phase = "run"
        self.notice = ""
        self.index = next(
            (i for i, candidate in enumerate(self.items) if candidate.key == item.key),
            self.index,
        )
        stack = self.stack
        count = item.count
        template_id = ""
        try:
            if count:
                template_id = pick_template(stack)
            existing = live_sandbox_ids(stack)
        except (CliError, OSError) as exc:
            self._abort_with_error(str(exc))
            return False
        run_obj = BenchmarkRun(stack, count, template_id, existing=existing)
        self.runs = {stack: run_obj}
        self.run_obj = run_obj
        if count:
            save_error = _clear_result(stack, item.key)
            if save_error:
                self.notice = save_error
            # New batch items get indices starting at len(existing); that first
            # index is this batch's id.
            self.batches[stack] = BatchInfo(item=item, batch_id=len(existing))
            run_obj.start()
        try:
            self.snap = run_obj.snapshot(
                tr("并发创建中…", "Creating concurrently…") if count else ""
            )
        except (CliError, OSError) as exc:
            self.notice = str(exc)
        return True

    def _abort_with_error(self, message: str) -> None:
        self.snap = BenchSnapshot(stack=self.stack, message=message)
        self.draw(note=tr("按任意键返回", "Press any key to return"))
        read_single_key(None)

    def _ensure_run(
        self, stack: str, existing: list[str] | None = None
    ) -> BenchmarkRun:
        if stack not in self.runs:
            self.runs[stack] = BenchmarkRun(
                stack,
                0,
                "",
                existing=existing if existing is not None else live_sandbox_ids(stack),
            )
        return self.runs[stack]

    def _next_batch_id(self) -> int:
        items = self.snap.items if self.snap is not None else []
        return max((item.index for item in items), default=-1) + 1

    def _refresh_run(self) -> None:
        run_obj = self.run_obj
        if run_obj is None:
            return
        try:
            self.snap = run_obj.refresh()
        except (CliError, OSError) as exc:
            message = tr(f"刷新失败：{exc}", f"Refresh failed: {exc}")
            self.log(message)
            self.notice = message
            return
        if self.snap.message and self.snap.message not in self.notice:
            # Engine-side refresh failures come back as snapshot.message.
            self.notice = self.snap.message
        self._maybe_record_batch()

    def _maybe_record_batch(self) -> None:
        """Store stats only for the batch started by this session, once finished."""

        info = self.batches.get(self.stack)
        run_obj = self.run_obj
        if info is None or info.recorded or run_obj is None:
            return
        if run_obj.pending() != 0:
            return
        snap = self.snap if self.snap is not None else run_obj.snapshot()
        stats = _snapshot_stats(snap, batch_start=info.batch_id)
        info.recorded = True
        save_error = _store_results(self.stack, info.item.key, stats)
        if save_error:
            self.log(save_error)
            self.notice = save_error

    def _main_quit(self) -> bool:
        if self.latency is not None:
            self.cancel_latency(exit_after=True)
            return self.latency is not None
        return False

    def _main_next_stack(self) -> bool:
        next_stack = STACKS[(STACKS.index(self.stack) + 1) % len(STACKS)]
        try:
            leftovers = live_sandbox_ids(next_stack)
        except (CliError, OSError) as exc:
            self.notice = str(exc)
            return True
        run_obj = self._ensure_run(next_stack, leftovers)
        self.stack = next_stack
        self.run_obj = run_obj
        self.items = _items_for(next_stack, leftovers)
        self.index = 0
        try:
            self.snap = run_obj.refresh(
                resample_load=False, load=self.snap.load if self.snap else None
            )
        except (CliError, OSError) as exc:
            self.notice = str(exc)
            return True
        self._maybe_record_batch()
        return True

    def _main_activate(self) -> bool:
        if not self.items:
            return True
        selected = self.items[self.index % len(self.items)]
        if selected.kind == "latency":
            error = self._start_latency(
                self.stack, selected, list(self.items), self.index
            )
            if error:
                self.log(error)
                self.notice = error
            return True
        if selected.kind == "burst" and self.run_obj is not None:
            # Refresh first so the batch start index is based on current items.
            self._refresh_run()
            if self.run_obj.pending() != 0:
                return True
            self.notice = ""
            self.draw(
                note=tr(
                    f"正在创建 {selected.count} 个沙箱…",
                    f"Creating {selected.count} sandboxes…",
                )
            )
            try:
                template = pick_template(self.stack)
            except (CliError, OSError) as exc:
                message = tr(f"创建失败：{exc}", f"Create failed: {exc}")
                self.log(message)
                self.notice = message
                return True
            batch_id = self._next_batch_id()
            save_error = _clear_result(self.stack, selected.key)
            if save_error:
                self.notice = save_error
            self.batches[self.stack] = BatchInfo(item=selected, batch_id=batch_id)
            try:
                self.run_obj.add_batch(selected.count, template)
                self.snap = self.run_obj.refresh(
                    resample_load=False, load=self.snap.load if self.snap else None
                )
            except (CliError, OSError) as exc:
                message = tr(f"创建失败：{exc}", f"Create failed: {exc}")
                self.log(message)
                self.notice = message
                return True
            self._maybe_record_batch()
        return True

    # -- destroy confirmation ----------------------------------------------
    def _destroy_targets(self) -> tuple[list[str], int, int, int]:
        """Return confirmed IDs and counts for created, existing and failed items."""

        snap = self.snap
        if snap is None:
            return [], 0, 0, 0
        ids: list[str] = []
        owned = existing = failed = 0
        for item in snap.items:
            if item.sandbox_id:
                ids.append(item.sandbox_id)
                if item.owned:
                    owned += 1
                else:
                    existing += 1
            elif item.state == "failed":
                failed += 1
        return ids, owned, existing, failed

    def _ask_destroy(self) -> bool:
        self._refresh_run()
        ids, owned, existing, failed = self._destroy_targets()
        count = owned + existing + failed
        if count <= 0:
            self.notice = tr("没有可删除的沙箱", "No sandboxes to destroy")
            return True
        # Even a single sandbox requires an explicit confirmation.
        self.pending_destroy = count
        self.pending_destroy_ids = ids
        self.pending_destroy_breakdown = (owned, existing, failed)
        self.notice = ""
        return True

    def _handle_destroy_key(self, key: str | None) -> None:
        if key in ("y", "Y"):
            self._confirm_destroy()
            return
        if key in (None, "timeout", "resize", "ignore"):
            return
        self.pending_destroy = 0
        self.pending_destroy_ids = []
        self.pending_destroy_breakdown = (0, 0, 0)
        self.notice = tr("已取消删除", "Delete cancelled")

    def _confirm_destroy(self) -> None:
        count = self.pending_destroy
        ids = list(self.pending_destroy_ids)
        self.pending_destroy = 0
        self.pending_destroy_ids = []
        self.pending_destroy_breakdown = (0, 0, 0)
        run_obj = self.run_obj
        if run_obj is None:
            return
        try:
            started = run_obj.destroy_async(ids)
        except (CliError, OSError) as exc:
            message = tr(f"清理失败：{exc}", f"Destroy failed: {exc}")
            self.log(message)
            self.notice = message
            return
        if not started:
            self.notice = tr("当前没有可清理的沙箱", "No sandboxes to destroy")
            self.log(self.notice)
            return
        self.log(
            tr(f"开始清理 {count} 个沙箱…", f"Destroying {count} sandboxes…")
        )
        try:
            self.snap = run_obj.refresh()
        except (CliError, OSError) as exc:
            self.notice = str(exc)

    # -- latency jobs -------------------------------------------------------
    def _progress_text(self) -> str:
        state = self.latency
        if state is None:
            return ""
        job = state.job
        if state.cancelled or getattr(job, "cancelled", False):
            return tr("正在清理…", "Cleaning up…")
        phase = str(getattr(job, "phase", "") or "running")
        phase_en = {
            "serial": "SERIAL",
            "concurrent": "CONCURRENT",
            "warmup": "WARMUP",
            "running": "SAMPLING",
        }.get(phase, phase.upper())
        phase_zh = {
            "serial": "串行",
            "concurrent": "并发",
            "warmup": "预热",
            "running": "采样",
        }.get(phase, phase_en)
        return tr(
            f"运行中 {phase_zh} {getattr(job, 'phase_done', 0)}/{getattr(job, 'phase_total', 0)}",
            f"RUNNING {phase_en} {getattr(job, 'phase_done', 0)}/{getattr(job, 'phase_total', 0)}",
        )

    def _start_latency(
        self,
        stack: str,
        item: TestItem,
        items: list[TestItem],
        index: int,
    ) -> str:
        """Start a latency test in the background; return an error (empty means started)."""

        if stack not in ("e2b", "agentenv", "cube"):
            return tr(
                "延迟测试仅支持 E2B、AgentENV 和 Cube",
                "Latency benchmark supports E2B, AgentENV and Cube",
            )
        if self.latency is not None:
            if self.latency.cancelled:
                return tr(
                    "延迟测试正在清理，请等待完成",
                    "The latency test is still cleaning up; please wait",
                )
            return tr("延迟测试正在运行", "A latency test is already running")
        try:
            template = pick_template(stack)
            if stack == "agentenv":
                from ..engine.agentenv_bench import AgentEnvBenchJob

                job = AgentEnvBenchJob(template)
            elif stack == "cube":
                from ..engine.cube_bench import CubeBenchJob

                scenario = item.scenario or "cri"
                mode = "c50" if scenario.endswith("-c50") else "small"
                path = scenario.split("-", 1)[0]
                job = CubeBenchJob(template, mode=mode, paths=(path,))
            else:
                from ..engine.latency import pick_bench_template

                bench_id, cpu, mem, spec_note = pick_bench_template()
                job = LatencyJob(bench_id, cpu=cpu, mem=mem, spec_note=spec_note)
        except (CliError, OSError) as exc:
            return str(exc)
        # Cube paths are already filtered by paths=; passing only= would stop the run immediately.
        kwargs = {} if stack == "cube" else {"only": item.scenario}
        # Drop old numbers when re-running so a failed run does not show stale results.
        previous = _results_for(stack).pop(item.key, None)
        state = LatencyState(
            job=job,
            item=item,
            stack=stack,
            thread=threading.Thread(target=job.run, kwargs=kwargs, daemon=True),
            previous=previous,
            frozen_items=list(items),
            frozen_index=index,
        )
        self.latency = state
        save_error = _save_results()
        try:
            state.thread.start()
        except Exception as exc:  # noqa: BLE001 - restore state if the thread cannot start
            if previous is not None:
                _results_for(stack)[item.key] = previous
            self.latency = None
            save_error = _save_results()
            return f"{exc}\n{save_error}" if save_error else str(exc)
        self.notice = save_error
        return ""

    def _collect_scenario_stats(self, job: object, item: TestItem) -> dict[str, float | None]:
        """Gather create/delete/server stats and error counts for a latency run."""

        scenario = job.scenario(item.scenario)  # type: ignore[attr-defined]
        stats: dict[str, float | None] = dict(scenario.stats())
        spec_stats = getattr(job, "spec_stats", None)
        if spec_stats is not None:
            stats.update(spec_stats())
        server_stats = getattr(scenario, "server_stats", None)
        if server_stats is not None:
            server = server_stats()
            for key in ("avg", "p50", "p95"):
                if server.get(key) is not None:
                    stats[f"server_{key}"] = server[key]
        # AgentENV measures both create and delete.
        destroy_stats = getattr(scenario, "destroy_stats", None)
        if destroy_stats is not None:
            destroyed = destroy_stats()
            for key in ("avg", "p50", "p95"):
                if destroyed.get(key) is not None:
                    stats[f"destroy_{key}"] = destroyed[key]
        delete_stats = getattr(scenario, "delete_stats", None)
        if delete_stats is not None:
            deleted = delete_stats()
            for key in ("avg", "p50", "p95"):
                if deleted.get(key) is not None:
                    stats[f"delete_{key}"] = deleted[key]
        # Store each concurrency level separately, one SUMMARY row per level.
        levels_of = getattr(scenario, "levels", None)
        if levels_of is not None:
            for level in levels_of():
                created = scenario.level_stats(level)
                removed = scenario.level_stats(level, delete=True)
                stats[f"c{level}_n"] = created.get("n") or 0
                for key in ("avg", "p50", "p95"):
                    if created.get(key) is not None:
                        stats[f"c{level}_{key}"] = created[key]
                    if removed.get(key) is not None:
                        stats[f"c{level}_del_{key}"] = removed[key]
        errors = int(getattr(scenario, "errors", 0) or 0)
        if errors:
            stats["errors"] = float(errors)
        return stats

    def _poll_latency(self) -> tuple[str, str]:
        """Store stats when the job ends; return (item label, error message)."""

        state = self.latency
        if state is None:
            return "", ""
        if isinstance(state.thread, threading.Thread) and state.thread.is_alive():
            return "", ""
        if state.cancelled:
            # The previous result was restored when cancellation was requested.
            self.latency = None
            return "", ""
        job = state.job
        item = state.item
        error = ""
        save_error = ""
        cube_stats = getattr(job, "stats", None)
        if cube_stats is not None:
            # Cube results are a flattened tier × path dict.
            try:
                collected = dict(cube_stats() or {})
            except Exception as exc:  # noqa: BLE001 - a broken result must not kill the TUI
                collected = {}
                error = str(exc)
            if collected:
                save_error = _store_results(state.stack, item.key, collected)
            error = error or str(getattr(job, "error", "") or "")
        else:
            try:
                stats = self._collect_scenario_stats(job, item)
            except Exception as exc:  # noqa: BLE001 - a broken result must not kill the TUI
                stats = {}
                error = str(exc)
            save_error = _store_results(state.stack, item.key, stats)
            error = error or str(getattr(job, "error", "") or "")
            errors = int(stats.get("errors") or 0)
            if not stats.get("n") and errors and not error:
                # Zero samples with recorded errors is a failure, not "finished".
                error = tr(
                    f"{item.label} 全部失败（{errors} 次）",
                    f"{item.label} failed ({errors} attempts)",
                )
        self.latency = None
        if save_error:
            error = f"{error}\n{save_error}" if error else save_error
        return item.label, error

    def cancel_latency(self, *, exit_after: bool = False) -> None:
        """Request cancellation, restore the old result, and wait for the worker."""

        state = self.latency
        if state is None:
            if exit_after:
                self.exit_after_cleanup = True
            return
        state.cancelled = True
        if exit_after:
            self.exit_after_cleanup = True
        cancel = getattr(state.job, "cancel", None)
        if callable(cancel):
            try:
                cancel()
            except Exception:  # noqa: BLE001 - best effort; the thread still owns cleanup
                pass
        # A cancelled rerun must not lose the result it replaced.
        results = _results_for(state.stack)
        if state.previous is not None:
            results[state.item.key] = state.previous
        else:
            results.pop(state.item.key, None)
        save_error = _save_results()
        if save_error:
            self.notice = save_error
        thread = state.thread
        if not isinstance(thread, threading.Thread) or not thread.is_alive():
            self.latency = None
        # Otherwise keep the state (and "Cleaning up…") until the thread ends;
        # _poll_latency clears it, and starting a new test is refused meanwhile.

    def _supervise_latency(self) -> None:
        """Poll the latency worker at the main-loop boundary and persist results."""

        finished, error = self._poll_latency()
        if not finished:
            return
        message = error or tr(f"{finished} 完成", f"{finished} finished")
        if self.run_obj is not None:
            self.log(message)
            try:
                self.snap = self.run_obj.refresh()
                if self.snap.message and self.snap.message not in self.notice:
                    self.notice = self.snap.message
            except (CliError, OSError) as exc:
                self.notice = str(exc)
            self._maybe_record_batch()
        if error:
            self.notice = error

    def run(self) -> None:
        """Main benchmark loop: poll, dispatch keys, and repaint."""

        self.draw()
        while True:
            self._supervise_latency()
            if self.exit_after_cleanup and self.latency is None:
                return
            progress = self._progress_text()
            cleaning = self.latency is not None and self.latency.cancelled
            key = read_single_key(0.4 if progress else POLL_SECONDS)
            if key == "resize":
                self.draw()
                continue
            if cleaning:
                # Keep waiting for the worker thread; _supervise_latency clears it.
                continue
            if self.pending_destroy:
                self._handle_destroy_key(key)
                self.draw()
                continue
            if key == "timeout":
                # Latency progress hides the grid: do not query the backend every 0.4s.
                if not progress:
                    self._refresh_run()
                self.draw()
                continue
            if key is None:
                if not progress:
                    self._refresh_run()
                self.draw()
                continue
            action = self._MAIN_KEYS.get(key)
            if action is None:
                self.draw()
                continue
            if action in ("_move_prev", "_move_next"):
                # Pure cursor movement: no backend query, just repaint.
                getattr(self, action)()
                self.draw()
                continue
            keep_going = getattr(self, action)()
            if not keep_going:
                return
            self.draw()


# ---------------------------------------------------------------- main ----
def _pick_setup(
    default_stack: str = "cube", session: BenchmarkSession | None = None
) -> tuple[str, TestItem] | None:
    """Compatibility wrapper: choose one item with the session state machine."""

    session = session or BenchmarkSession(default_stack)
    item = session.select()
    if item is None:
        return None
    return session.stack, item


def run_benchmark_panel(default_stack: str = "cube") -> None:
    """Show existing sandboxes, run the selected item, and poll until q."""

    session = BenchmarkSession(default_stack)
    # Reentrant when called from interactive_loop, which already holds the session.
    with alternate_screen():
        chosen = _pick_setup(default_stack, session)
        if chosen is None:
            return
        stack, item = chosen
        if session.stack != stack or not session.items:
            session.stack = stack
            session._load_setup(stack)
        session.index = next(
            (i for i, candidate in enumerate(session.items) if candidate.key == item.key),
            session.index,
        )
        if not session.begin(item):
            return
        session.run()
