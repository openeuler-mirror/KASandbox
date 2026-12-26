"""Progress-bar meters shared by the monitor and benchmark pages."""

from __future__ import annotations

from ..translations import tr
from ..style import paint, visible_width

#: Filled bar glyph; unfilled slots stay blank.
BAR_FILLED = "■"
BAR_TRACK = " "

#: Fixed label column width so progress bars line up.
LABEL_WIDTH = 10
#: Gap between label, bar, percentage, and detail.
CELL_GAP = 2


def meter_color(percent: float) -> int:
    """Green below 60%, yellow below 85%, red from 85% up."""

    if percent >= 85:
        return 196
    if percent >= 60:
        return 226
    return 46


def bar(percent: float, width: int = 16) -> str:
    """Render a bar; usage above 0 fills at least one cell."""

    pct = max(0.0, min(100.0, float(percent)))
    filled = int(round(width * pct / 100))
    if pct > 0 and filled == 0:
        filled = 1
    filled = max(0, min(width, filled))
    return paint(BAR_FILLED * filled, meter_color(pct)) + BAR_TRACK * (width - filled)


def label_cell(label: str, gap: int = CELL_GAP) -> str:
    """Pad a label to the fixed column width plus gap."""

    pad = " " * max(0, LABEL_WIDTH - visible_width(label))
    return f"{label}{pad}" + " " * gap


def meter_line(
    label: str,
    percent: float,
    detail: str,
    width: int = 16,
    *,
    label_width: int = LABEL_WIDTH,
    gap: int = CELL_GAP,
) -> str:
    """Render one meter line: label, bar, percentage, and detail."""

    pct_text = f"{max(0.0, min(100.0, float(percent))):5.1f}%"
    pad = " " * max(0, label_width - visible_width(label)) + " " * gap
    text = f"{label}{pad}{bar(percent, width)}" + " " * gap + pct_text
    if detail:
        text += " " * gap + detail
    return text


def load_meters(load, width: int = 16) -> list[str]:
    """Build the CPU, memory, hugepages, and disk meters."""

    lines = [
        meter_line(
            "CPU",
            load.cpu_percent,
            tr(f"{load.cores} 核", f"{load.cores} cores"),
            width,
        ),
        meter_line(
            tr("内存", "Memory"),
            load.memory_percent,
            f"{load.memory_used_mb / 1024:.1f}G/{load.memory_total_mb / 1024:.0f}G",
            width,
        ),
    ]
    if load.hugepages_total:
        size_gib = load.hugepage_size_kb / 1024 / 1024
        used_gib = (load.hugepages_total - load.hugepages_free) * size_gib
        total_gib = load.hugepages_total * size_gib
        percent = 100.0 * used_gib / total_gib if total_gib else 0.0
        lines.append(
            meter_line(
                tr("大页", "Hugepages"),
                percent,
                tr(
                    f"{used_gib:.1f}G/{total_gib:.0f}G（空闲 {load.hugepages_free * size_gib:.1f}G）",
                    f"{used_gib:.1f}G/{total_gib:.0f}G ({load.hugepages_free * size_gib:.1f}G free)",
                ),
                width,
            )
        )
    else:
        lines.append(label_cell(tr("大页", "Hugepages")) + paint(tr("未配置", "not configured"), 240))
    if load.disk_total_gb:
        used = max(0.0, load.disk_total_gb - load.disk_free_gb)
        percent = 100.0 * used / load.disk_total_gb
        lines.append(
            meter_line(
                tr("磁盘", "Disk"),
                percent,
                tr(
                    f"{used:.1f}G/{load.disk_total_gb:.1f}G（可用 {load.disk_free_gb:.1f}G）",
                    f"{used:.1f}G/{load.disk_total_gb:.1f}G ({load.disk_free_gb:.1f}G available)",
                ),
                width,
            )
        )
    return lines
