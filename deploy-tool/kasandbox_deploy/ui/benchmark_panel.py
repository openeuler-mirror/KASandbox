"""Benchmark page: create N sandboxes concurrently and watch them tile by tile."""

from __future__ import annotations

import json
import shutil
import sys  # Tests patch this module’s terminal streams.
import threading
import time
from dataclasses import dataclass
from pathlib import Path

from ..core.errors import CliError
from ..core.paths import state_dir
from ..engine.benchmark import (
    BenchmarkRun,
    BenchSnapshot,
    live_sandbox_ids,
    pick_template,
)
from ..engine.latency import LatencyJob, latency_stats
from ..engine.sandbox_monitor import node_load
from ..translations import tr
from ..style import box, brand_header, fit, paint, pad as style_pad, section_title, visible_width
from .loop import draw_frame, read_single_key
from .meters import load_meters
from .sandbox_panel import MONITOR_STACKS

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
SQUARE_CELL = 1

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


def squares(snap: BenchSnapshot, per_row: int) -> list[str]:
    """Simple row-per-line helper for callers that just want cells."""

    cells = _painted_cells(snap)
    return [
        " ".join(cells[index : index + per_row])
        for index in range(0, len(cells), per_row)
    ]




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

#: Per-backend test results: stack → item key → {avg, p50, p95, n, max}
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


def _save_results() -> None:
    try:
        path = _results_path()
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(_RESULTS, ensure_ascii=False), encoding="utf-8")
    except OSError:
        pass


def _results_for(stack: str) -> dict[str, dict[str, float]]:
    _load_results()
    return _RESULTS.setdefault(stack, {})


def _store_results(stack: str, key: str, stats: dict[str, float | None]) -> None:
    _results_for(stack)[key] = {k: v for k, v in stats.items() if v is not None}
    _save_results()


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
            TestItem("native-c50", "LATENCY NATIVE 50/50 x8", "latency", scenario="native-c50")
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


def _frozen_selection(stack: str, index: int) -> tuple[list[TestItem], int]:
    """Test items and selection to display right now; frozen during a latency run."""

    job = _ACTIVE_JOB.get("job")
    frozen = _ACTIVE_JOB.get("items")
    if job is not None and frozen:
        return list(frozen), int(_ACTIVE_JOB.get("index") or 0)
    items = _items_for(stack)
    return items, index % len(items)


def _grid_visible(items: list[TestItem], index: int) -> bool:
    """Latency tests hide the SANDBOX grid (their sandboxes are not tracked there)."""

    if _active_progress():
        return False
    item = items[index % len(items)]
    return item.kind != "latency"


def _sel(items: list[TestItem], index: int) -> str:
    """Selection line, including RUNNING progress of the active latency job."""

    return _selector_line(items, index, _active_progress())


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
    """One row per Cube tier, plus a delta row when both paths ran."""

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
        if stats.get(f"t{index}_delta") is not None:
            delta = stats[f"t{index}_delta"]
            verdict = (
                f"{int(stats.get(f't{index}_passes') or 0)}/{rounds}"
                if rounds > 1
                else ("YES" if (stats.get(f"t{index}_pass") or 0) > 0 else "NO")
            )
            rows.append(
                f"{label + ' delta':<24}"
                f"{'':>11}"
                f"{'':>11}"
                f"{delta:>+8.1f}%"
                f"{verdict:>6}"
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


        levels = _levels_in(stats)
        if levels:
            # Group by concurrency level: create and delete rows for comparison.
            rows.append(item.label)
            for level in levels:
                for kind, prefix in (("create", ""), ("delete", "del_")):
                    keys = [f"c{level}_{prefix}{stat}" for stat in ("avg", "p50", "p95")]
                    if all(stats.get(key) is None for key in keys):
                        continue
                    rows.append(
                        _result_row(
                            f"{LEVEL_INDENT}c={level:<2} {kind}",
                            [_value(stats, key) for key in keys],
                        )
                    )
            continue
        rows.append(
            _result_row(item.label, [_value(stats, key) for key in ("avg", "p50", "p95")])
        )
        # Server/destroy stats are collected but not shown as extra rows.
        if item.kind == "latency":
            keys = [f"delete_{stat}" for stat in ("avg", "p50", "p95")]
            if any(stats.get(key) is not None for key in keys):
                rows.append(
                    _result_row(
                        f"{LEVEL_INDENT}delete",
                        [_value(stats, key) for key in keys],
                    )
                )
    return rows


def _snapshot_stats(snap: BenchSnapshot) -> dict[str, float | None]:
    """Samples for batch creation: ``created_at - started_at`` in ms."""

    durations = [
        (item.created_at - item.started_at) * 1000
        for item in snap.items
        if item.created_at and item.started_at and item.created_at >= item.started_at
    ]
    return latency_stats(durations)


# ------------------------------------------------------------- render ----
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
    # Fixed page order; latency tests hide the grid so unrelated squares do not mislead.
    optional = [(tr("环境", "ENVIRONMENT"), box(tr("环境", "ENVIRONMENT"), env, width))]
    if show_grid:
        optional.append((tr("沙箱网格", "SANDBOX GRID"), box(tr("沙箱网格", "SANDBOX GRID"), body, width)))
    optional.append((tr("事件", "EVENTS"), box(tr("事件", "EVENTS"), event_lines, width)))
    head_blocks: list[tuple[str, list[str]]] = []
    if selector_line is not None:
        head_blocks.append((tr("测试项", "TEST ITEM"), box(tr("测试项", "TEST ITEM"), [selector_line], width)))
    head_blocks.append((tr("概览", "SUMMARY"), box(tr("概览", "SUMMARY"), summary_lines, width)))

    included = list(optional)
    if max_lines is not None:
        # On short terminals drop EVENTS, then ENVIRONMENT, then GRID.
        drop_order = ("EVENTS", "ENVIRONMENT", "SANDBOX GRID")
        total = sum(len(b.splitlines()) for _, b in head_blocks + included)
        for name in drop_order:
            if total <= max_lines:
                break
            for item in list(included):
                if item[0] == name:
                    total -= len(item[1].splitlines())
                    included.remove(item)
                    break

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
    """Assemble a full frame as lines; pad to a fixed height so centering stays stable."""

    # Center using the real terminal width, not the page width.
    columns = columns if columns is not None else width + 4
    indent = " " * max(0, (columns - width) // 2)
    frame = [
        *(indent + fit(line, width) for line in brand_header(width, rows)),
        indent + section_title(
            tr("基准测试", "BENCHMARK"), stack.upper(), width
        ),
    ]
    budget = max(6, rows - len(frame) - 2)   # Reserve the footer and one spare line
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
    frame.extend(indent + line for line in body)
    hint = note or tr(
        "\u2190\u2192 选择项  Tab 切换沙箱  Enter 运行  D 清理  Q 返回 ",
        "\u2190\u2192 Item  Tab Switch sandbox  Enter Run  D Destroy  Q Back ",
    )
    stamp = clock or time.strftime("%Y-%m-%d %H:%M:%S")
    footer = (
        paint(f" {stamp}", 244)
        + " " * max(1, width - visible_width(stamp) - visible_width(hint) - 1)
        + paint(hint, 51, bold=True)
    )
    if visible_width(footer) > width:
        footer = note or "←→  Enter  Tab  D  Q"
    frame.append(indent + fit(footer, width))
    return frame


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


# --------------------------------------------------------------- setup ----
def _pick_setup(default_stack: str) -> tuple[str, TestItem] | None:
    """Pick a test item in-page: ←→ item, Tab backend, Enter run, q back."""

    stack = default_stack if default_stack in STACKS else "cube"
    index = 0
    notice = ""
    while True:
        items, index = _frozen_selection(stack, index)
        _poll_latency()                      # Persist immediately on completion
        progress = _active_progress()
        snap = BenchmarkRun(stack, 0, "", existing=live_sandbox_ids(stack)).snapshot()
        _draw(
            snap,
            stack,
            note=notice
            or tr(
                "\u2190\u2192 选择项  Tab 切换沙箱  Enter 运行  Q 返回",
                "\u2190\u2192 Item  Tab Switch sandbox  Enter Run  Q Back",
            ),
            items=items,
            selector_line=_selector_line(items, index, progress),
            results=_results_for(stack),
            show_grid=_grid_visible(items, index),
        )
        notice = ""
        key = read_single_key(0.4 if progress else None)
        if key == "resize":
            continue          # Repaint at the new size
        finished_label, finished_error = _poll_latency()
        if finished_label:                   # Just finished: repaint with results
            if finished_error:
                notice = tr(f"{finished_label} 失败: {finished_error}", f"{finished_label} failed: {finished_error}")
            continue
        if key in (None, "q", "Q", "esc"):
            if key is None:
                if _active_progress():
                    continue
                return None
            _cancel_latency()
            return None
        if key in ("left", "h", "H"):
            index = (index - 1) % len(items)
        elif key in ("right", "l", "L"):
            index = (index + 1) % len(items)
        elif key == "\t":
            stack = STACKS[(STACKS.index(stack) + 1) % len(STACKS)]
            index = 0
        elif key in ("", "\r", "\n"):
            item = items[index % len(items)]
            if item.kind == "latency":
                error = _start_latency(stack, item)
                if error:
                    notice = error
                else:
                    # Freeze the list and cursor for this run so the selection does not jump.
                    _ACTIVE_JOB.update(items=items, index=index)
                continue
            return stack, item


# ------------------------------------------------- latency benchmark ----
#: Current latency job; runs in a background thread and fills SUMMARY when done.
_ACTIVE_JOB: dict[str, object] = {
    "job": None,
    "item": None,
    "stack": "",
    "thread": None,
    #: Test items and cursor frozen during a run (see _frozen_selection).
    "items": None,
    "index": None,
}


def _active_progress() -> str:
    job = _ACTIVE_JOB.get("job")
    if job is None:
        return ""
    phase_en = {
        "serial": "SERIAL",
        "concurrent": "CONCURRENT",
        "warmup": "WARMUP",
        "running": "SAMPLING",
    }.get(job.phase, job.phase.upper())
    phase_zh = {
        "serial": "串行",
        "concurrent": "并发",
        "warmup": "预热",
        "running": "采样",
    }.get(job.phase, phase_en)
    return tr(
        f"运行中 {phase_zh} {job.phase_done}/{job.phase_total}",
        f"RUNNING {phase_en} {job.phase_done}/{job.phase_total}",
    )


def _start_latency(stack: str, item: TestItem) -> str:
    """Start a latency test in the background; return an error (empty means started)."""

    if stack not in ("e2b", "agentenv", "cube"):
        return "Latency benchmark supports E2B, AgentENV and Cube"
    if _ACTIVE_JOB.get("job") is not None:
        return "A latency test is already running"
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
    except CliError as exc:
        return str(exc)
    # Cube paths are already filtered by paths=; passing only= would stop the run immediately.
    kwargs = {} if stack == "cube" else {"only": item.scenario}
    # Drop old numbers when re-running so a failed run does not show stale results.
    _ACTIVE_JOB.update(previous=_results_for(stack).pop(item.key, None))
    thread = threading.Thread(target=job.run, kwargs=kwargs, daemon=True)
    _ACTIVE_JOB.update(job=job, item=item, stack=stack, thread=thread)
    thread.start()
    return ""


def _poll_latency() -> tuple[str, str]:
    """Store stats when the job ends; return (item label, error message)."""

    job = _ACTIVE_JOB.get("job")
    thread = _ACTIVE_JOB.get("thread")
    item = _ACTIVE_JOB.get("item")
    if job is None or item is None:
        return "", ""
    if isinstance(thread, threading.Thread) and thread.is_alive():
        return "", ""
    cube_stats = getattr(job, "stats", None)
    if cube_stats is not None:
        # Cube results are a flattened tier × path dict.
        collected = cube_stats()
        if collected:
            _store_results(str(_ACTIVE_JOB.get("stack") or "cube"), item.key, collected)
        error = job.error
        _ACTIVE_JOB.update(
            job=None, item=None, stack="", thread=None, items=None, index=None
        )
        return item.label, error
    scenario = job.scenario(item.scenario)
    stats = dict(scenario.stats())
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
    stack_name = str(_ACTIVE_JOB.get("stack") or "e2b")
    if stats.get("n"):
        _store_results(stack_name, item.key, stats)
    else:
        # No samples: store an empty result so the table shows "—".
        _store_results(stack_name, item.key, {})
    error = job.error
    _ACTIVE_JOB.update(job=None, item=None, stack="", thread=None, items=None, index=None)
    return item.label, error


def _cancel_latency() -> None:
    job = _ACTIVE_JOB.get("job")
    thread = _ACTIVE_JOB.get("thread")
    if job is not None:
        job.cancel()
    if isinstance(thread, threading.Thread):
        thread.join(timeout=5)
    _ACTIVE_JOB.update(job=None, item=None, stack="", thread=None, items=None, index=None)


def _ensure_run(
    runs: dict[str, BenchmarkRun],
    stack: str,
    *,
    count: int = 0,
    template_id: str = "",
    existing: list[str] | None = None,
) -> BenchmarkRun:
    """One benchmark session per backend; switching keeps each one's state."""

    if stack not in runs:
        runs[stack] = BenchmarkRun(
            stack,
            count,
            template_id,
            existing=existing if existing is not None else live_sandbox_ids(stack),
        )
        if count:
            runs[stack].start()
    return runs[stack]


# ---------------------------------------------------------------- main ----
def run_benchmark_panel(default_stack: str = "cube") -> None:
    """Show existing sandboxes, run the selected item, and poll until q."""

    chosen = _pick_setup(default_stack)
    if chosen is None:
        return
    stack, item = chosen
    items = _items_for(stack)
    index = next((i for i, it in enumerate(items) if it.key == item.key), 0)
    count = item.count

    try:
        template_id = pick_template(stack) if count else ""
    except CliError as exc:
        _draw(
            BenchSnapshot(stack=stack, load=node_load(), message=str(exc)),
            stack,
            note="Press any key to return",
            items=items,
            selector_line=_selector_line(items, index, _active_progress()),
            results=_results_for(stack),
            show_grid=_grid_visible(items, index),
        )
        read_single_key(None)
        return

    runs: dict[str, BenchmarkRun] = {}
    runs[stack] = BenchmarkRun(
        stack, count, template_id, existing=live_sandbox_ids(stack)
    )
    if count:
        runs[stack].start()
    run_obj = runs[stack]
    snap = run_obj.snapshot("Creating concurrently\u2026" if count else "")
    _draw(
        snap,
        stack,
        items=items,
        selector_line=_selector_line(items, index, _active_progress()),
        results=_results_for(stack),
        show_grid=_grid_visible(items, index),
    )

    while True:
        finished, latency_error = _poll_latency()
        if finished:
            run_obj._log(
                f"{finished} finished" if not latency_error
                else tr(f"{finished} 失败: {latency_error}", f"{finished} failed: {latency_error}")
            )
        progress = _active_progress()
        key = read_single_key(0.4 if progress else POLL_SECONDS)
        if key == "resize":
            continue
        snap = run_obj.refresh()
        results = _results_for(stack)
        if item.kind == "burst" and item.key not in results and run_obj.pending() == 0:
            stats = _snapshot_stats(snap)
            if stats.get("n"):
                _store_results(stack, item.key, stats)
                results = _results_for(stack)
        if key is None:
            _draw(
                snap,
                stack,
                items=items,
                selector_line=_sel(items, index),
                results=results,
                show_grid=_grid_visible(items, index),
            )
            continue
        if key in ("q", "Q", "esc"):
            # Exit: keep sandboxes and cancel any running latency test.
            _cancel_latency()
            return
        if key in ("x", "X", "d", "D"):
            # Destroy only what this run created; leave pre-existing sandboxes untouched.
            _draw(
                run_obj.snapshot(),
                stack,
                items=items,
                selector_line=_sel(items, index),
                results=results,
                show_grid=_grid_visible(items, index),
            )
            if not run_obj.destroy_async():
                _draw(
                    run_obj.snapshot(),
                    stack,
                    items=items,
                    selector_line=_sel(items, index),
                    results=results,
                    show_grid=_grid_visible(items, index),
                )
            snap = run_obj.refresh()
            _draw(
                snap,
                stack,
                items=items,
                selector_line=_sel(items, index),
                results=results,
                show_grid=_grid_visible(items, index),
            )
            continue
        if key in ("left", "h", "H", "right", "l", "L"):
            step = -1 if key in ("left", "h", "H") else 1
            index = (index + step) % len(items)
            _draw(
                snap,
                stack,
                items=items,
                selector_line=_sel(items, index),
                results=results,
                show_grid=_grid_visible(items, index),
            )
            continue
        if key in ("", "\r", "\n"):
            selected = items[index % len(items)]
            if selected.kind == "latency":
                error = _start_latency(stack, selected)
                if error:
                    run_obj._log(f"Latency test failed: {error}")
                snap = run_obj.refresh()
                _draw(
                    snap,
                    stack,
                    items=items,
                    selector_line=_sel(items, index),
                    results=_results_for(stack),
                    show_grid=_grid_visible(items, index),
                )
                continue
            if selected.kind == "burst" and run_obj.pending() == 0:
                # Draw an immediate frame while picking a template.
                _draw(
                    snap,
                    stack,
                    note=f"Creating {selected.count} sandboxes\u2026",
                    items=items,
                    selector_line=_sel(items, index),
                    results=results,
                    show_grid=_grid_visible(items, index),
                )
                try:
                    tpl = pick_template(stack)
                except CliError as exc:
                    run_obj._log(f"Create failed: {exc}")
                else:
                    run_obj.add_batch(selected.count, tpl)
                    item = selected
                    count = selected.count
                    results = _results_for(stack)
                    snap = run_obj.refresh(resample_load=False, load=snap.load)
            _draw(
                snap,
                stack,
                items=items,
                selector_line=_sel(items, index),
                results=results,
                show_grid=_grid_visible(items, index),
            )
            continue
        if key == "\t":
            next_stack = STACKS[(STACKS.index(stack) + 1) % len(STACKS)]
            leftovers = live_sandbox_ids(next_stack)
            _draw(
                BenchSnapshot(stack=next_stack, load=snap.load),
                next_stack,
                items=_items_for(next_stack, leftovers),
                selector_line=_selector_line(_items_for(next_stack, leftovers), 0),
                results=_results_for(next_stack),
            )
            stack = next_stack
            run_obj = _ensure_run(runs, stack, existing=leftovers)
            items = _items_for(stack, leftovers)
            index = 0
            item = items[index]
            count = item.count
            snap = run_obj.refresh(resample_load=False, load=snap.load)
            _draw(
                snap,
                stack,
                items=items,
                selector_line=_sel(items, index),
                results=_results_for(stack),
                show_grid=_grid_visible(items, index),
            )
            continue
        _draw(
            snap,
            stack,
            items=items,
            selector_line=_selector_line(items, index, _active_progress()),
            results=results,
            show_grid=_grid_visible(items, index),
        )
