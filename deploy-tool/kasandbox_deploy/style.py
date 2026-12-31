"""Terminal presentation primitives for the installer."""

from __future__ import annotations

import os
import re
import shutil
import sys
import unicodedata
from typing import Sequence

KASANDBOX_COLOR = 51
RESET = "\x1b[0m"
ANSI_RE = re.compile(r"\x1b\[[0-9;]*m")
TERMINAL_SEQUENCE_RE = re.compile(r"\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\))")
COLOR = (
    "--no-color" not in sys.argv
    and os.environ.get("NO_COLOR") is None
    and os.environ.get("TERM") != "dumb"
    and sys.stdout.isatty()
)


def strip_terminal_sequences(text: str) -> str:
    """Remove terminal formatting from text written to persistent logs."""
    return TERMINAL_SEQUENCE_RE.sub("", text)


def paint(
    text: str,
    fg: int | None = None,
    bold: bool = False,
    dim: bool = False,
    bg: int | None = None,
) -> str:
    if not COLOR:
        return text
    attrs: list[str] = []
    if bold:
        attrs.append("1")
    if dim:
        attrs.append("2")
    if fg is not None:
        attrs.append(f"38;5;{fg}")
    if bg is not None:
        attrs.append(f"48;5;{bg}")
    return f"\x1b[{';'.join(attrs)}m{text}{RESET}" if attrs else text


def accent(text: str, *, bold: bool = False) -> str:
    return paint(text, 231, bold=bold)


def warning(text: str) -> str:
    return paint(text, 220)


def error(text: str) -> str:
    return paint(text, 196, bold=True)


def environment_marker(ok: bool) -> str:
    return paint("✓", 46) if ok else paint("×", 196)


def status_marker(status: str) -> str:
    if status == "done":
        return paint("✓", 46)
    if status == "failed":
        return paint("×", 196)
    if status == "running":
        return paint("→", 51)
    if status == "skipped":
        return paint("–", 244)
    return paint("·", 240)




def char_width(ch: str) -> int:
    return 2 if unicodedata.east_asian_width(ch) in ("W", "F") else 1


def visible_width(text: str) -> int:
    return sum(char_width(ch) for ch in ANSI_RE.sub("", text))


def pad(text: str, width: int) -> str:
    return text + " " * max(0, width - visible_width(text))


def center(text: str, width: int) -> str:
    gap = max(0, width - visible_width(text))
    left = gap // 2
    return " " * left + text + " " * (gap - left)


def fit(text: str, width: int) -> str:
    if visible_width(text) <= width:
        return pad(text, width)
    plain = ANSI_RE.sub("", text)
    result = ""
    size = 0
    for ch in plain:
        cw = char_width(ch)
        if size + cw > width:
            break
        result += ch
        size += cw
    return pad(result, width)


def box(title: str, lines: Sequence[str], width: int) -> str:
    inner = width - 2
    title_text = f" {title} "
    top = paint("╭", 240) + paint(title_text, 45, bold=True)
    top += paint("─" * max(0, width - 2 - visible_width(title_text)) + "╮", 240)
    body = [
        paint("│", 240) + " " + fit(line, inner - 2) + " " + paint("│", 240)
        for line in lines
    ]
    bottom = paint("╰" + "─" * inner + "╯", 240)
    return "\n".join([top, *body, bottom])




def terminal_width(maximum: int = 100) -> int:
    return max(8, min(maximum, shutil.get_terminal_size((maximum, 32)).columns - 1))


def terminal_heading(title: str) -> str:
    return paint("KASandbox", KASANDBOX_COLOR, bold=True) + paint(f"  /  {title}", 250)


#: Product title line shared by the home page and feature subpages.
PRODUCT_LINE = "E2B   ·   Cube   ·   AgentENV"


def brand_header(width: int, rows: int) -> list[str]:
    """Brand header for subpages: logo and product title line."""

    logo_width = max(visible_width(line) for line in KASANDBOX_LOGO)
    lines: list[str] = []
    if rows >= 28 and width >= logo_width + 2:
        lines.extend(
            paint(center(line, width), KASANDBOX_COLOR, bold=True)
            for line in KASANDBOX_LOGO
        )
    else:
        lines.append(paint(center("KASandbox", width), KASANDBOX_COLOR, bold=True))
    lines.append(paint(center(PRODUCT_LINE, width), KASANDBOX_COLOR))
    return lines


def section_title(title: str, current: str, width: int) -> str:
    """Title above a content box: page title / current category, without the brand prefix."""

    text = f"{title} / {current}" if current else title
    return fit(paint(text, KASANDBOX_COLOR, bold=True), width)


def section_rule(label: str, width: int, *, indent: int = 0) -> str:
    """Render a section rule; ``indent`` shifts the whole rule right."""

    text = f"{label} " if indent else f" {label} "
    text = fit(text, min(visible_width(text), max(0, width - indent)))
    left = paint(text, 51, bold=True)
    rule = "─" * max(0, width - indent - visible_width(text))
    return " " * indent + left + paint(rule, 238)


def kv_line(
    label: str,
    value: str,
    color: int = 231,
    bold: bool = False,
    width: int = 18,
    *,
    label_color: int | None = 244,
    label_bold: bool = False,
) -> str:
    label_text = (
        paint(label, label_color, bold=label_bold)
        if label_color is not None
        else label
    )
    return pad(label_text, width) + " " + paint(value, color, bold=bold)


def package_color(value: str) -> int:
    normalized = value.strip().lower()
    missing = (
        normalized in ("missing", "unknown", "-")
        or normalized.startswith("not installed")
        or value.strip().startswith("未安装")
    )
    return 226 if missing else 231


def package_display(label: str, value: str) -> str:
    normalized = value.strip().lower()
    missing = (
        normalized in ("missing", "unknown", "-")
        or normalized.startswith("not installed")
        or value.strip().startswith("未安装")
    )
    if missing:
        from .translations import tr

        return tr("未安装", "Not installed")
    return value


def wrap_text(text: str, width: int, *, indent: str = "") -> list[str]:
    """Wrap by visible width, preserving ANSI color sequences and counting wide characters as 2 columns."""

    if width <= 0:
        return [indent + text]
    lines: list[str] = []
    current = ""
    size = 0
    index = 0
    while index < len(text):
        match = ANSI_RE.match(text, index)
        if match:
            current += match.group(0)
            index = match.end()
            continue
        char = text[index]
        index += 1
        if char == "\n":
            lines.append(current)
            current, size = "", 0
            continue
        char_width_value = char_width(char)
        if size + char_width_value > width:
            # Prefer breaking at a space; otherwise hard-break per character.
            cut = current.rfind(" ")
            if cut > 0 and visible_width(current[:cut]) >= width * 0.6:
                lines.append(current[:cut])
                remainder = current[cut + 1:]
                current = remainder
                size = visible_width(remainder)
            else:
                lines.append(current)
                current, size = "", 0
        current += char
        size += char_width_value
    lines.append(current)
    return [indent + line for line in lines]


def compact_title(text: str) -> list[str]:
    glyphs = {
        "A": ["█▀█", "█▀█", "▀ ▀"],
        "B": ["█▀▄", "█▀▄", "▀▀ "],
        "D": ["█▀▄", "█ █", "▀▀ "],
        "E": ["█▀▀", "██▄", "▀▀▀"],
        "K": ["█▄▀", "█▀▄", "▀ ▀"],
        "L": ["█  ", "█  ", "▀▀▀"],
        "N": ["█▄ █", "█ ▀█", "▀  ▀"],
        "O": ["█▀█", "█ █", "▀▀▀"],
        "P": ["█▀█", "█▀▀", "▀  "],
        "R": ["█▀█", "█▀▄", "▀ ▀"],
        "S": ["█▀▀", "▀▀█", "▀▀▀"],
        "U": ["█ █", "█ █", "▀▀▀"],
        "X": ["█ █", "▄▀▄", "▀ ▀"],
    }
    rows = ["", "", ""]
    for index, character in enumerate(text.upper()):
        glyph = glyphs[character]
        glyph_width = max(visible_width(part) for part in glyph)
        glyph = [pad(part, glyph_width) for part in glyph]
        if index:
            for row in range(3):
                rows[row] += " "
        for row, part in enumerate(glyph):
            rows[row] += part
    max_width = max(visible_width(row) for row in rows)
    return [pad(row, max_width) for row in rows]


KASANDBOX_LOGO = compact_title("KASANDBOX")

#: Home page banner (five-row ASCII logo, larger than the three-row KASANDBOX glyphs).
HOST_LOGO = [
    "   ____  ____  _______   __________  ____    __________ ",
    "  / __ \\/ __ \\/ ____/ | / / ____/ / / / /   / ____/ __ \\",
    " / / / / /_/ / __/ /  |/ / __/ / / / / /   / __/ / /_/ /",
    "/ /_/ / ____/ /___/ /|  / /___/ /_/ / /___/ /___/ _, _/ ",
    "\\____/_/   /_____/_/ |_/_____/\\____/_____/_____/_/ |_|  ",
]
