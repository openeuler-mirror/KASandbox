"""Full-screen sandbox monitor."""

from __future__ import annotations

import shutil
import sys
from datetime import datetime, timezone

from ..core.prefs import MONITOR_STACKS, monitor_stack, set_monitor_stack
from ..engine.sandbox_monitor import SandboxSnapshot, snapshot
from ..translations import tr
from ..style import box, brand_header, fit, paint, section_title, visible_width
from .loop import draw_frame, read_single_key
from .meters import load_meters

REFRESH_SECONDS = 3.0
#: Visible rows in the SANDBOXES list; it scrolls beyond that.
SANDBOX_VISIBLE_ROWS = 8

_STACK_BADGE = {"e2b": "E2B", "cube": "CUBE", "agentenv": "AGENTENV", "all": "ALL"}


def stack_label(stack: str) -> str:
    """Display name for the current sandbox stack in the title."""

    name = (stack or "").lower()
    if name == "all":
        return tr("全部", "ALL")
    return _STACK_BADGE.get(name, stack)


def _human_age(started_at: str) -> str:
    if not started_at:
        return "—"
    try:
        moment = datetime.fromisoformat(started_at.replace("Z", "+00:00"))
    except ValueError:
        return started_at[:19]
    if moment.tzinfo is None:
        moment = moment.replace(tzinfo=timezone.utc)
    seconds = max(0, int((datetime.now(timezone.utc) - moment).total_seconds()))
    if seconds < 60:
        return f"{seconds}s"
    if seconds < 3600:
        return f"{seconds // 60}m"
    return f"{seconds // 3600}h{(seconds % 3600) // 60:02d}m"


def _summary_lines(snap: SandboxSnapshot) -> list[str]:
    """SUMMARY lines: allocated resources, then sandbox counts."""

    allocated = tr(
        f"CPU 已分配 {snap.allocated_cpu} 核  ·  内存 {snap.allocated_memory_mb / 1024:.1f} GiB",
        f"CPU allocated {snap.allocated_cpu} cores  ·  "
        f"Memory {snap.allocated_memory_mb / 1024:.1f} GiB",
    )

    counts = snap.by_state
    overall = tr(
        f"就绪 {snap.ready}  ·  总数 {snap.total}  ·  "
        f"运行 {counts.get('running', 0)}  ·  暂停 {counts.get('paused', 0)}  ·  "
        f"错误 {counts.get('error', 0) + counts.get('failed', 0)}",
        f"Ready {snap.ready}  ·  Total {snap.total}  ·  "
        f"Running {counts.get('running', 0)}  ·  Paused {counts.get('paused', 0)}  ·  "
        f"Error {counts.get('error', 0) + counts.get('failed', 0)}",
    )
    return [allocated, overall]


def _host_lines(snap: SandboxSnapshot) -> list[str]:
    """Environment panel meters: CPU, memory, hugepages, and disk."""

    return load_meters(snap.load, width=16)


def _sandbox_columns(width: int) -> tuple[int, int, int]:
    """Column widths that make a row span the whole SANDBOXES box."""

    inner = width - 4
    fixed = 5 + 9 + 4 + 7 + 8 + 6  # TYPE, STATE, CPU, MEM, UPTIME + separators
    spare = max(0, inner - fixed)
    if spare >= 16:
        id_width = max(8, int(spare * 0.45))
        alias_width = spare - id_width
    else:
        id_width = max(1, spare // 2)
        alias_width = max(1, spare - id_width)
    return id_width, alias_width, inner


def _rjust(text: str, width: int) -> str:
    """Right-align by terminal display width (CJK is two columns)."""

    text = str(text)
    if visible_width(text) >= width:
        return fit(text, width)
    return " " * (width - visible_width(text)) + text


def _sandbox_lines(snap: SandboxSnapshot, width: int, offset: int = 0, limit: int = SANDBOX_VISIBLE_ROWS) -> list[str]:
    """Fixed-height sandbox list; ``offset`` scrolls inside it."""

    id_width, alias_width, inner = _sandbox_columns(width)
    header = tr(
        f"{fit('沙箱 ID', id_width)} {fit('类型', 5)} {fit('别名', alias_width)} "
        f"{fit('状态', 9)} {_rjust('CPU', 4)} {_rjust('内存', 7)} {_rjust('运行时长', 8)}",
        f"{fit('SANDBOX ID', id_width)} {fit('TYPE', 5)} {fit('ALIAS', alias_width)} "
        f"{fit('STATE', 9)} {_rjust('CPU', 4)} {_rjust('MEM', 7)} {_rjust('UPTIME', 8)}",
    )
    lines = [paint(header, 244), paint("─" * inner, 238)]

    visible: list[str] = []
    if snap.error:
        visible.append(paint(snap.error, 196))
    elif not snap.rows:
        visible.append(paint(tr("没有运行中的沙箱", "No running sandboxes"), 244))
    else:
        for row in snap.rows[offset : offset + limit]:
            alias = row.alias or row.template_id or "—"
            tag = (row.stack or snap.stack or "").upper()[:5]
            cpu = row.cpu if isinstance(row.cpu, (int, float)) else 0
            mem_mb = row.memory_mb if isinstance(row.memory_mb, (int, float)) else 0
            state_raw = row.state or "unknown"
            state_text = tr({
                "running": "运行中", "ready": "就绪", "paused": "暂停",
                "error": "错误", "failed": "失败", "creating": "创建中",
                "starting": "启动中", "unknown": "未知",
            }.get(state_raw.lower(), state_raw), state_raw)
            visible.append(
                f"{fit(row.sandbox_id, id_width)} {fit(tag, 5)} "
                f"{fit(alias, alias_width)} "
                f"{fit(state_text, 9)} "
                f"{_rjust(cpu, 4)} {_rjust(f'{mem_mb / 1024:.1f}G', 7)} "
                f"{_rjust(_human_age(row.started_at), 8)}"
            )

    total = len(snap.rows)
    while len(visible) < limit:
        visible.append("")
    lines.extend(visible)

    if total > limit:
        first = min(offset + 1, total)
        last = min(offset + limit, total)
        position = f"{first}-{last}/{total}"
    else:
        position = tr(f"共 {total}", f"{total} total")
    lines.append(paint(tr(f"↑↓ 滚动    {position}", f"↑↓ Scroll    {position}"), 244))
    return lines


def render_lines(snap: SandboxSnapshot, width: int = 100, offset: int = 0) -> list[str]:
    """Build the page as plain lines (no TTY needed)."""

    body: list[str] = []
    for block in (
        box(tr("概览", "SUMMARY"), _summary_lines(snap), width),
        box(tr("环境", "ENVIRONMENT"), _host_lines(snap), width),
        box(tr("沙箱", "SANDBOXES"), _sandbox_lines(snap, width, offset), width),
    ):
        body.extend(block.splitlines())
    return body


def _visible_rows(rows: int) -> int:
    return min(SANDBOX_VISIBLE_ROWS, max(1, rows - 13))


def render(snap: SandboxSnapshot, stack: str, offset: int = 0) -> None:
    """Keep the sandbox table and navigation visible on short terminals."""
    columns, rows = shutil.get_terminal_size((100, 32))
    width = max(12, min(110, columns - 2))
    indent = " " * max(0, (columns - width) // 2)
    head = [
        *brand_header(width, rows),
        section_title(
            tr("沙箱监控", "SANDBOX MONITOR"), stack_label(stack), width
        ),
    ]
    limit = _visible_rows(rows)
    summaries = _summary_lines(snap)
    body = box(tr("概览", "SUMMARY"), summaries if rows >= 20 else summaries[:1], width).splitlines()
    table = box(tr("沙箱", "SANDBOXES"), _sandbox_lines(snap, width, offset, limit), width).splitlines()
    environment = box(tr("环境", "ENVIRONMENT"), _host_lines(snap), width).splitlines()
    if len(head + body + table + environment) + 2 <= rows:
        body.extend(environment)
    body.extend(table)

    clock = datetime.now().strftime("%Y-%m-%d %H:%M:%S")
    hints = tr("↑↓ 滚动  Tab 切换沙箱  R 刷新  Q 返回 ", "↑↓ Scroll  Tab Switch sandbox  R Refresh  Q Back ")
    footer = (
        paint(f" {clock}", 244)
        + " " * max(1, width - visible_width(clock) - visible_width(hints) - 2)
        + paint(hints, 51, bold=True)
    )
    if visible_width(footer) > width:
        footer = tr("↑↓ 滚动  Tab 沙箱  R  Q", "↑↓ Scroll  Tab Sandbox  R  Q")
    lines = [indent + fit(line, width) for line in head + body + [footer]]
    # Absolute-position repaint avoids flicker on the 3s refresh.
    draw_frame(lines, rows=rows, columns=columns, tag="sandbox-monitor")


def run_sandbox_monitor(stack: str | None = None) -> None:
    """Refresh loop for the monitor page; returns when the operator quits."""

    if not sys.stdout.isatty():
        raise RuntimeError(tr("沙箱监控需要交互式终端", "Sandbox monitor requires an interactive terminal"))
    stack = (stack or monitor_stack()).lower()
    if stack not in MONITOR_STACKS:
        stack = monitor_stack()
    stacks = list(MONITOR_STACKS)
    snap = snapshot(stack)
    offset = 0
    render(snap, stack, offset)
    while True:
        key = read_single_key(REFRESH_SECONDS)
        if key == "resize":
            render(snap, stack, offset)
            continue
        if key is None or key in ("q", "Q", "esc"):
            return
        if key in ("up", "k", "K"):
            offset = max(0, offset - 1)
            render(snap, stack, offset)
        elif key in ("down", "j", "J"):
            offset = min(max(0, len(snap.rows) - _visible_rows(shutil.get_terminal_size((100, 32)).lines)), offset + 1)
            render(snap, stack, offset)
        elif key in ("1", "2", "3", "4"):
            stack = stacks[int(key) - 1]
            set_monitor_stack(stack)
            snap = snapshot(stack)
            offset = 0
            render(snap, stack, offset)
        elif key == "\t":
            index = stacks.index(stack)
            stack = stacks[(index + 1) % len(stacks)]
            set_monitor_stack(stack)
            snap = snapshot(stack)
            offset = 0
            render(snap, stack, offset)
        elif key in ("r", "R", "timeout"):
            snap = snapshot(stack)
            offset = min(offset, max(0, len(snap.rows) - _visible_rows(shutil.get_terminal_size((100, 32)).lines)))
            render(snap, stack, offset)
        else:
            render(snap, stack, offset)
