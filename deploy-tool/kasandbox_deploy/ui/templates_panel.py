"""Live template / Harbor management screen."""

from __future__ import annotations

import concurrent.futures
import json
import shutil
import sys
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path

from ..core.errors import CliError
from ..core.paths import E2B_TEMPLATE_STORAGE
from ..engine import harbor_registry, template_agentenv, template_cube, template_e2b
from ..style import (
    box,
    brand_header,
    fit,
    paint,
    section_title,
    wrap_text,
)
from ..translations import tr
from .create_panel import CreateFlow, flow_for
from .loop import alternate_screen, draw_frame, read_single_key
from .view import page_frame

REFRESH_SECONDS = 5.0
#: Gap between columns.
COLUMN_GAP = 6

STACKS = (
    ("harbor", "Harbor"),
    ("cube", "Cube"),
    ("e2b", "E2B"),
    ("agentenv", "AgentENV"),
)

STACK_TITLES = {
    "harbor": "HARBOR REPOSITORIES",
    "cube": "CUBE TEMPLATES",
    "e2b": "E2B TEMPLATES",
    "agentenv": "AGENTENV TEMPLATES",
}


@dataclass
class ListRow:
    key: str
    title: str
    status: str = ""
    detail: str = ""  # template image (Harbor: artifact tags)
    meta: str = ""  # template ID (empty for Harbor)
    path: str = ""  # persistent template path (E2B build dir / Cube template dir)
    artifact_count: int = 0  # Harbor repositories only
    tags_loaded: bool = True  # Harbor tags are fetched lazily for visible rows


@dataclass
class PendingAction:
    """A build/push running in a background thread."""

    thread: threading.Thread
    box: dict
    stack: str


@dataclass
class PanelState:
    stack: str = "cube"
    cursor: int = 0
    rows: list[ListRow] = field(default_factory=list)
    row_error: str = ""
    availability: dict[str, bool] = field(default_factory=dict)
    message: str = ""
    message_color: int = 244
    confirm_delete: bool = False
    last_fetch: float = 0.0
    last_stack: str = ""
    flow: CreateFlow | None = None  # create/push/pull flow shown in ACTIONS
    field_index: int = 0
    input_text: str = ""
    pending: PendingAction | None = None  # background action; builds must not block the TUI
    pending_started: float = 0.0


#: Availability/list caches reused by Tab switches and auto-refresh.
_AVAIL_TTL = 30.0
_ROWS_TTL = 5.0
_availability_cache: dict[str, tuple[float, dict[str, bool]]] = {}
_rows_cache: dict[str, tuple[float, list[ListRow], str]] = {}


def _probe_availability(force: bool = False) -> dict[str, bool]:
    now = time.monotonic()
    cached = _availability_cache.get("all")
    if cached and not force and now - cached[0] < _AVAIL_TTL:
        return cached[1]
    probes = {
        "harbor": harbor_registry.harbor_available,
        "cube": template_cube.cube_available,
        "e2b": template_e2b.e2b_available,
        "agentenv": template_agentenv.agentenv_available,
    }
    result: dict[str, bool] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=len(probes)) as pool:
        futures = {pool.submit(fn): name for name, fn in probes.items()}
        for future in concurrent.futures.as_completed(futures):
            name = futures[future]
            try:
                result[name] = bool(future.result())
            except Exception:  # noqa: BLE001 - probe failure means unavailable
                result[name] = False
    _availability_cache["all"] = (now, result)
    return result


# ------------------------------------------------------- backend rows ----
def _load_harbor_tags(rows: list[ListRow]) -> None:
    """Fetch artifact tags only for the Harbor rows that are visible now."""

    pending = [row for row in rows if not row.tags_loaded]
    if not pending:
        return

    def fetch(row: ListRow) -> tuple[ListRow, list[str] | None]:
        try:
            return row, harbor_registry.list_artifact_tags(row.key)
        except Exception:  # noqa: BLE001 - tags are best effort; keep the list usable
            return row, None

    with concurrent.futures.ThreadPoolExecutor(max_workers=min(8, len(pending))) as pool:
        for row, tags in pool.map(fetch, pending):
            row.tags_loaded = True
            if tags is None:
                row.detail = tr("标签读取失败", "tags unavailable")
            elif tags:
                row.detail = ", ".join(tags)
            elif row.artifact_count:
                row.detail = tr(f"{row.artifact_count} 个制品", f"{row.artifact_count} artifacts")
            else:
                row.detail = "—"


def _fetch_harbor_rows() -> tuple[list[ListRow], str]:
    if not harbor_registry.harbor_available():
        return [
            ListRow(
                key="",
                title=tr("Harbor 不可用（缺少 .env）", "Harbor unavailable (missing .env)"),
                status="UNAVAILABLE",
            )
        ], ""
    repos = harbor_registry.list_repositories_with_counts()
    if not repos:
        return [ListRow(key="", title=tr("（无仓库）", "(no repositories)"), status="")], ""
    # Show every repository (the list scrolls); tags are fetched lazily per
    # visible row in _list_lines instead of eagerly truncating at 40.
    rows = [
        ListRow(
            key=name,
            title=name,
            status="REPO",
            artifact_count=count,
            tags_loaded=False,
        )
        for name, count in repos
    ]
    return rows, ""


def _fetch_cube_rows() -> tuple[list[ListRow], str]:
    if not template_cube.cube_available():
        return [
            ListRow(
                key="",
                title=tr("Cube 不可用（:3000）", "Cube unavailable (:3000)"),
                status="UNAVAILABLE",
            )
        ], ""
    parsed = template_cube.list_template_rows_fast()
    if parsed is None:
        # Fall back to the CLI when the API is unavailable (slower).
        text = template_cube.list_templates()
        parsed = template_cube.parse_template_rows(text)
    if not parsed:
        return [ListRow(key="", title=tr("（无模板）", "(no templates)"), status="")], ""
    rows: list[ListRow] = []
    for item in parsed:
        alias = item.alias if item.alias and item.alias != "-" else tr("（未命名）", "(unnamed)")
        # Image reference for the detail row; shorten the digest so the name still fits.
        detail = _short_digest((item.image or "").strip())
        rows.append(
            ListRow(
                key=item.template_id,
                title=alias,
                status=item.status,
                meta=item.template_id,
                detail=detail,
                path=_cube_template_path(item.template_id),
            )
        )
    return rows, ""


def _fetch_e2b_rows() -> tuple[list[ListRow], str]:
    if not template_e2b.e2b_available():
        return [ListRow(key="", title=tr("E2B 不可用", "E2B unavailable"), status="UNAVAILABLE")], ""
    records = template_e2b.list_template_records()
    if not records:
        return [ListRow(key="", title=tr("（无模板）", "(no templates)"), status="")], ""
    rows: list[ListRow] = []
    for record in records:
        status = record["status"].upper()
        # Mark ready metadata whose local build files are gone (e.g. cleared from /tmp).
        build_id = record.get("build_id") or ""
        local_exists = bool(build_id) and (E2B_TEMPLATE_STORAGE / build_id).is_dir()
        if status in ("READY", "RUNNING") and build_id and not local_exists:
            status = "FILES MISSING"
        local = str(E2B_TEMPLATE_STORAGE / build_id) if build_id else ""
        if local and not local_exists:
            local = tr(f"{local}（缺失）", f"{local} (missing)")
        rows.append(
            ListRow(
                key=record["template_id"] or record["alias"],
                title=record["alias"] or tr("（未命名）", "(unnamed)"),
                status=status,
                # Template ID; the build image comes from metadata.json in the build dir.
                meta=record["template_id"],
                detail=_e2b_from_image(build_id),
                path=local,
            )
        )
    return rows, ""


def _fetch_agentenv_rows() -> tuple[list[ListRow], str]:
    if not template_agentenv.agentenv_available():
        return [
            ListRow(
                key="",
                title=tr("AgentENV 不可用（:8000 / aenv）", "AgentENV unavailable (:8000 / aenv)"),
                status="UNAVAILABLE",
            )
        ], ""
    text = template_agentenv.list_templates()
    rows: list[ListRow] = []
    stripped = text.strip()
    if stripped.startswith("["):
        try:
            payload = json.loads(stripped)
        except json.JSONDecodeError:
            payload = None
        if isinstance(payload, list):
            for item in payload:
                if not isinstance(item, dict):
                    continue
                names = item.get("names") or item.get("aliases") or []
                if isinstance(names, list):
                    title = ",".join(str(n) for n in names) or tr("（未命名）", "(unnamed)")
                else:
                    title = str(names or tr("（未命名）", "(unnamed)"))
                tid = str(item.get("templateID") or item.get("templateId") or item.get("id") or "")
                status = str(item.get("buildStatus") or item.get("status") or "").upper()
                rows.append(
                    ListRow(
                        key=tid or title,
                        title=title,
                        status=status,
                        meta=tid,
                        # aenv's list has no image field; leaving it empty skips the image row.
                    )
                )
            return rows or [
                ListRow(key="", title=tr("（无模板）", "(no templates)"), status="")
            ], ""
    for line in text.splitlines():
        line = line.strip()
        if not line:
            continue
        key = line.split()[0]
        rows.append(ListRow(key=key, title=line[:64], status="", meta=key))
    return rows or [ListRow(key="", title=tr("（无模板）", "(no templates)"), status="")], ""


#: Per-backend row fetchers, keyed by stack id.
_FETCHERS = {
    "harbor": _fetch_harbor_rows,
    "cube": _fetch_cube_rows,
    "e2b": _fetch_e2b_rows,
    "agentenv": _fetch_agentenv_rows,
}


def _fetch_rows(stack: str) -> tuple[list[ListRow], str]:
    """Return ``(rows, error)`` for *stack*; errors are shown separately."""

    fetcher = _FETCHERS.get(stack)
    if fetcher is None:
        return [], ""
    try:
        return fetcher()
    except (CliError, OSError) as exc:
        return [], str(exc)
    except Exception as exc:  # noqa: BLE001 - a malformed reply must not kill the TUI
        return [], f"{type(exc).__name__}: {exc}"


def _status_cell(status: str) -> str:
    upper = (status or "unknown").upper()
    labels = {
        "READY": tr("就绪", "READY"), "AVAILABLE": tr("可用", "AVAILABLE"), "OK": tr("正常", "OK"),
        "FAILED": tr("失败", "FAILED"), "ERROR": tr("错误", "ERROR"), "UNAVAILABLE": tr("不可用", "UNAVAILABLE"),
        "PENDING": tr("等待", "PENDING"), "BUILDING": tr("构建中", "BUILDING"),
        "DISTRIBUTING": tr("分发中", "DISTRIBUTING"), "PULLING": tr("拉取中", "PULLING"),
        "UNKNOWN": tr("未知", "UNKNOWN"),
        "FILES MISSING": tr("文件缺失", "FILES MISSING"),
        "REPO": tr("仓库", "REPO"),
    }
    shown = labels.get(upper, upper)
    if upper in ("READY", "AVAILABLE", "OK"):
        return paint(shown, 46, bold=True)
    if upper in ("FAILED", "ERROR", "UNAVAILABLE"):
        return paint(shown, 196, bold=True)
    if upper in ("PENDING", "BUILDING", "DISTRIBUTING", "PULLING"):
        return paint(shown, 226, bold=True)
    return paint(shown, 244)


def _flow_key(stack: str) -> str:
    """Shortcut for the create/push action: p on Harbor, b elsewhere."""

    return "p" if stack == "harbor" else "b"


def _action_lines(stack: str) -> list[str]:
    """Visible action entries below the list."""

    key = "P" if stack == "harbor" else "B"
    verb_zh = "推送" if stack == "harbor" else "构建"
    verb_en = "Push" if stack == "harbor" else "Build"
    return [
        tr(
            f"  [{key}] {verb_zh}    [D] 删除   [R] 刷新",
            f"  [{key}] {verb_en}    [D] Delete   [R] Refresh",
        )
    ]


def _help_for(stack: str) -> str:
    key = "P" if stack == "harbor" else "B"
    verb_zh = "推送" if stack == "harbor" else "构建"
    verb_en = "Push" if stack == "harbor" else "Build"
    return tr(
        f"↑↓ 移动  Tab 切换沙箱  {key} {verb_zh}  D 删除  R 刷新  Q 返回 ",
        f"↑↓ Move  Tab Switch sandbox  {key} {verb_en}  D Delete  R Refresh  Q Back ",
    )


def _one_line(text: str, limit: int = 160) -> str:
    """Keep footer/status on one line so wrapping cannot break the layout."""

    compact = " ".join(str(text or "").split())
    return compact if len(compact) <= limit else compact[: max(0, limit - 1)] + "…"


def _stack_lines(state: PanelState, content_width: int) -> list[str]:
    lines: list[str] = []
    for index, (key, label) in enumerate(STACKS):
        ok = state.availability.get(key, False)
        selected = key == state.stack
        marker = "›" if selected else " "
        state_text = tr("就绪", "READY") if ok else tr("不可用", "UNAVAILABLE")
        state_color = 46 if ok else 244
        prefix = (
            f" {marker} "
            f"{paint(f'[{index + 1}]', 244)}  "
            f"{paint(label, 231, bold=selected)}"
        )
        right = paint(state_text, state_color, bold=ok)
        status_w = _list_columns(content_width)[2]
        lines.append(fit(prefix, content_width - status_w) + fit(right, status_w))
    return lines


def _cube_template_path(template_id: str) -> str:
    """Local directory of a Cube template: /data/log/template/<id>_<version>."""

    if not template_id:
        return ""
    base = Path("/data/log/template")
    candidates = sorted(base.glob(f"{template_id}_*")) if base.is_dir() else []
    if candidates:
        return str(candidates[-1])
    if (base / template_id).is_dir():
        return str(base / template_id)
    missing = base / template_id
    return tr(f"{missing}（未找到）", f"{missing} (not found)")


def _short_digest(reference: str) -> str:
    """Shorten only the sha256 digest to 12 characters so the row fits."""

    value = (reference or "").strip()
    if not value:
        return ""
    if "@sha256:" in value:
        head, tail = value.split("@sha256:", 1)
        return f"{head}@sha256:{tail[:12]}"
    return value


def _e2b_from_image(build_id: str) -> str:
    """Read the build image from ``from_image`` in ``metadata.json``."""

    if not build_id:
        return ""
    path = E2B_TEMPLATE_STORAGE / build_id / "metadata.json"
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError, TypeError):
        return ""
    if not isinstance(data, dict):
        return ""
    return str(data.get("from_image") or "")


def _list_columns(content_width: int) -> tuple[int, int, int]:
    """Return (title, detail, status) widths that add up to *content_width*."""

    status_w = min(14, max(6, content_width // 5))
    title_w = max(8, int(content_width * 0.34))
    detail_w = max(6, content_width - title_w - status_w - COLUMN_GAP)
    overflow = title_w + detail_w + status_w + COLUMN_GAP - content_width
    if overflow > 0:
        detail_w = max(6, detail_w - overflow)
        overflow = title_w + detail_w + status_w + COLUMN_GAP - content_width
    if overflow > 0:
        title_w = max(8, title_w - overflow)
    return title_w, detail_w, status_w


def _list_header(stack: str, content_width: int) -> str:
    # Harbor lists repositories; other stacks list template names.
    left = tr("仓库", "REPOSITORY") if stack == "harbor" else tr("名称", "NAME")
    detail_header = tr("标签", "TAGS") if stack == "harbor" else tr("模板 ID", "TEMPLATE ID")
    title_w, detail_w, status_w = _list_columns(content_width)
    return (
        "   " + paint(fit(left, max(4, title_w - 3)), 244)
        + " " * COLUMN_GAP
        + paint(fit(detail_header, detail_w), 244)
        + paint(fit(tr("状态", "STATUS"), status_w), 244)
    )


def _flow_lines(state: PanelState, content_width: int) -> list[str]:
    """Hint, input field, and shortcut help for the current step."""

    flow = state.flow
    assert flow is not None
    field = flow.fields[min(state.field_index, len(flow.fields) - 1)]
    inner = content_width - 4
    lines: list[str] = []
    prompt = f"{state.field_index + 1}/{len(flow.fields)} · {field.label}"
    lines.extend(paint(chunk, 231, bold=True) for chunk in wrap_text(prompt, inner, indent="  "))

    hint = field.hint or tr(f"按 Enter 确认 {field.label}", f"Enter {field.label}")
    lines.extend(paint(chunk, 244) for chunk in wrap_text(tr(f"提示：{hint}", f"Hint: {hint}"), inner, indent="  "))

    typed = state.input_text
    placeholder = f"[{field.default}] " if field.default and not typed else ""
    lines.extend(_input_lines(f"{placeholder}{typed}_", inner))
    lines.append(paint(f"  {_submit_hint(flow, state)} · " + tr("Esc 取消", "Esc Cancel"), 244))
    return lines


def _input_lines(text: str, inner: int) -> list[str]:
    """Render a wrapped ``›`` input line shared by the form and delete prompt."""

    prefix = "  › "
    chunks = wrap_text(text, max(8, inner - len(prefix)))
    lines = [paint(prefix + chunks[0], 51, bold=True)]
    lines.extend(paint(" " * len(prefix) + chunk, 51, bold=True) for chunk in chunks[1:])
    return lines


def _submit_hint(flow: CreateFlow, state: PanelState) -> str:
    """Last step says build/push; earlier steps say next."""

    if state.field_index < len(flow.fields) - 1:
        return tr("Enter 下一步", "Enter Next")
    if getattr(flow, "stack", "") == "harbor":
        return tr("Enter 推送", "Enter Push")
    return tr("Enter 构建", "Enter Build")


def _handle_stack_key(state: PanelState, key: str) -> bool:
    """Tab cycles stacks and number keys select directly."""

    if key == "\t":
        keys = [item[0] for item in STACKS]
        state.stack = keys[(keys.index(state.stack) + 1) % len(keys)]
    elif key in ("1", "2", "3", "4"):
        state.stack = STACKS[int(key) - 1][0]
    else:
        return False
    state.cursor = 0
    state.message = ""
    return True


def _message_lines(state: PanelState, content_width: int) -> list[str]:
    """Validation and status messages, wrapped so they cannot be swallowed."""

    if not state.message:
        return []
    lines = [paint("─" * max(8, content_width - 2), 238)]
    lines.extend(
        paint(chunk, state.message_color)
        for chunk in wrap_text(state.message, content_width - 4, indent="  ")
    )
    return lines


def _actions_lines(state: PanelState, content_width: int) -> list[str]:
    """Action buttons stay visible; the active step or delete prompt appears below a separator."""

    lines = list(_action_lines(state.stack))
    if state.flow is not None:
        lines.append(paint("─" * max(8, content_width - 2), 238))
        lines.extend(_flow_lines(state, content_width))
        # Validation errors must stay visible while the form is still active.
        lines.extend(_message_lines(state, content_width))
        return lines
    if state.confirm_delete:
        row = _selected(state)
        target = (row.title or row.key) if row else "?"
        inner = content_width - 4
        lines.append(paint("─" * max(8, content_width - 2), 238))
        lines.append(paint(tr(f"  删除 {target}？", f"  Delete {target}?"), 226, bold=True))
        lines.extend(
            paint(chunk, 244)
            for chunk in wrap_text(tr("Enter y 确认，n 取消", "Enter y to confirm, n to cancel"), inner, indent="  ")
        )
        typed = state.input_text
        entry = f"{'[n] ' if not typed else ''}{typed}_"
        lines.extend(_input_lines(entry, inner))
        lines.extend(_message_lines(state, content_width))
        return lines
    lines.extend(_message_lines(state, content_width))
    return lines


def _confirm_input(state: PanelState) -> None:
    """Submit the confirmation input as y/n."""

    answer = state.input_text.strip().lower()
    state.input_text = ""
    if answer in ("y", "yes"):
        state.confirm_delete = False
        _do_delete(state)
        return
    if answer in ("", "n", "no"):
        state.confirm_delete = False
        _set_msg(state, tr("已取消删除", "Delete cancelled"), 244)
        return
    # Set the message directly; _set_msg would clear confirm_delete.
    state.message = tr("请输入 y 或 n", "Enter y or n")
    state.message_color = 226


def _pending_progress_text(stack: str, elapsed: int) -> str:
    """In-progress build/push hint with elapsed seconds."""

    if stack == "e2b":
        return tr(f"E2B 构建中 · {elapsed}s", f"E2B build in progress · {elapsed}s")
    if stack == "cube":
        return tr(f"Cube 构建中 · {elapsed}s", f"Cube build in progress · {elapsed}s")
    if stack == "harbor":
        return tr(f"Harbor 推送中 · {elapsed}s", f"Harbor push in progress · {elapsed}s")
    if stack == "agentenv":
        if elapsed >= 90:
            return tr(
                f"AgentENV 拉取中 · {elapsed}s（超过 90s 通常是 Docker Hub 超时，请使用完整 Harbor 引用）",
                f"AgentENV pull in progress · {elapsed}s"
                " (>90s usually indicates a Docker Hub timeout; use a full Harbor reference)",
            )
        return tr(f"AgentENV 拉取中 · {elapsed}s", f"AgentENV pull in progress · {elapsed}s")
    return tr(f"运行中 · {elapsed}s", f"Running · {elapsed}s")


def _start_action(state: PanelState, flow: CreateFlow) -> None:
    """Run build/push in a background thread; _poll_pending collects the result."""

    if state.pending is not None:
        _set_msg(
            state,
            tr("已有构建/推送任务进行中，请等待完成", "A build/push is already in progress; please wait"),
            226,
        )
        return

    box: dict = {}

    def run() -> None:
        try:
            box["result"] = flow.action(flow.values)  # type: ignore[operator]
        except Exception as exc:  # noqa: BLE001 - shown in the UI
            box["error"] = exc

    thread = threading.Thread(target=run, daemon=True)
    state.pending = PendingAction(
        thread=thread, box=box, stack=getattr(flow, "stack", state.stack)
    )
    state.pending_started = time.time()
    state.message = _pending_progress_text(state.pending.stack, 0)
    state.message_color = 226
    thread.start()


def _poll_pending(state: PanelState) -> None:
    """Update the message and list after the background action finishes."""

    pending = state.pending
    if pending is None:
        return
    if pending.thread.is_alive():
        elapsed = int(time.time() - state.pending_started)
        state.message = _pending_progress_text(pending.stack or state.stack, elapsed)
        state.message_color = 226
        return
    box = pending.box
    state.pending = None
    if "error" in box:
        _set_msg(state, tr(f"失败：{box['error']}", f"Failed: {box['error']}"), 196)
        return
    first = str(box.get("result") or tr("完成", "Done")).splitlines()[0]
    _set_msg(state, tr(f"完成：{first}", f"Done: {first}"), 46)
    # A finished build/push changes the list; force a fresh fetch.
    _safe_refresh(state, force=True)


def _flow_advance(state: PanelState) -> None:
    """Accept the current field; run the action after the last one."""

    flow = state.flow
    if flow is None:
        return
    field = flow.fields[state.field_index]
    value = state.input_text.strip() or field.default
    if not value:
        _set_msg(state, tr(f"{field.label} 不能为空", f"{field.label} must not be empty"), 196)
        return
    flow.values[field.key] = value
    state.input_text = ""
    state.message = ""
    state.field_index += 1
    if state.field_index < len(flow.fields):
        return
    state.flow = None
    _start_action(state, flow)


def _detail_lines(state: PanelState, content_width: int) -> list[str]:
    """Image and persistent path rows below the selected item."""

    if state.stack == "harbor" or not state.rows:
        return []
    if not (0 <= state.cursor < len(state.rows)):
        return []
    row = state.rows[state.cursor]
    out: list[str] = []
    image = (row.detail or "").strip()
    if image:
        out.append(paint(fit(f"     {tr('镜像', 'IMAGE')}  {image}", content_width), 244))
    if row.path:
        out.append(paint(fit(f"     {tr('路径', 'PATH')}   {row.path}", content_width), 244))
    return out


def _list_lines(state: PanelState, content_width: int, max_rows: int) -> list[str]:
    lines: list[str] = [_list_header(state.stack, content_width)]
    lines.append(paint("─" * max(8, content_width), 240))
    if state.row_error:
        # Error text gets its own wrapped rows instead of being squeezed into
        # the narrow title column (where HTTP status codes were cut off).
        lines.extend(
            paint(chunk, 196)
            for chunk in wrap_text(state.row_error, max(8, content_width - 4), indent="  ")
        )
        while len(lines) < min(6, max_rows):
            lines.append("")
        return lines
    if not state.rows:
        lines.append(paint("  " + tr("（空）", "(empty)"), 244))
        # Placeholder rows keep the list box from jumping in height.
        while len(lines) < min(6, max_rows):
            lines.append("")
        return lines

    start = 0
    # Header + separator take 2 rows; detail rows take more below the selection.
    body_rows = max(1, max_rows - 3 - len(_detail_lines(state, content_width)))
    if state.cursor >= body_rows:
        start = state.cursor - body_rows + 1
    window = state.rows[start : start + body_rows]
    if state.stack == "harbor":
        # Only the rows visible in this window pay for artifact tag lookups.
        _load_harbor_tags(window)

    title_w, detail_w, status_w = _list_columns(content_width)

    for offset, row in enumerate(window):
        index = start + offset
        selected = index == state.cursor
        marker = "›" if selected else " "
        title = paint(fit(row.title, max(4, title_w - 3)), 231, bold=selected)
        cell = row.detail if state.stack == "harbor" else (row.meta or "—")
        id_cell = paint(fit(cell, detail_w), 244)
        row_text = f" {marker} " + title + " " * COLUMN_GAP + id_cell
        lines.append(
            fit(row_text, content_width - status_w)
            + fit(_status_cell(row.status), status_w)
        )
        if selected:
            lines.extend(_detail_lines(state, content_width))

    # Pad blank lines when the list is short so the box height stays stable.
    min_body = min(8, body_rows)
    target = min_body + 2 + len(_detail_lines(state, content_width))
    while len(lines) < target:
        lines.append("")
    total = len(state.rows)
    if total:
        range_text = f"{start + 1}-{min(start + len(window), total)} / {total}"
        if state.stack == "harbor":
            range_text += "  ·  " + tr(
                f"共 {total} 个仓库（↑↓ 滚动，标签按可见行加载）",
                f"{total} repositories (↑↓ scroll; tags load per visible row)",
            )
        lines.append(paint(fit(range_text, content_width), 240))
    return lines


def render(state: PanelState) -> None:
    """Draw the page with the shared page frame."""

    terminal = shutil.get_terminal_size((100, 32))
    columns, rows = terminal.columns, terminal.lines
    width = max(12, min(110, columns - 2))
    content_width = width - 4

    current_stack = dict(STACKS).get(state.stack, state.stack)
    title = f"{tr('模板', 'TEMPLATES')} / {current_stack}"
    head = [*brand_header(width, rows), section_title(tr("模板", "TEMPLATES"), current_stack, width)]

    category = box(tr("分类", "CATEGORIES"), _stack_lines(state, content_width), width).splitlines()
    action_lines = box(tr("操作", "ACTIONS"), _actions_lines(state, content_width), width).splitlines()
    list_budget = max(4, rows - len(head) - len(category) - len(action_lines) - 4)
    list_body = _list_lines(state, content_width, list_budget)
    stack_titles_zh = {
        "harbor": "Harbor 镜像仓库", "cube": "Cube 模板",
        "e2b": "E2B 模板", "agentenv": "AgentENV 模板",
    }
    list_box = box(
        tr(stack_titles_zh.get(state.stack, "模板"), STACK_TITLES.get(state.stack, "TEMPLATES")),
        list_body,
        width,
    ).splitlines()
    body = [*category, *list_box, *action_lines]

    # The delete prompt and form live in ACTIONS; the footer always shows navigation hints.
    hints = (
        _help_for(state.stack),
        tr("↑↓ Tab  B/D/R  Q ", "↑↓ Tab  B/D/R  Q "),
    )
    lines = page_frame(
        title,
        body,
        hints,
        width=width,
        columns=columns,
        rows=rows,
        header=head,
    )
    # Absolute-position repaint avoids flicker on the 5s refresh.
    draw_frame(lines, rows=rows, columns=columns, tag="templates")


def _delete_selected(state: PanelState, row: ListRow) -> str:
    """Dispatch a delete to the backend that owns the current stack."""

    if state.stack == "harbor":
        return harbor_registry.delete_repository(row.key)
    if state.stack == "cube":
        return template_cube.delete_template(row.key)
    if state.stack == "e2b":
        return template_e2b.delete_template(row.key)
    return template_agentenv.delete_template(row.key)


def _do_delete(state: PanelState) -> None:
    """Run the confirmed delete, then refresh the list."""

    row = _selected(state)
    if row is None or not row.key:
        _set_msg(state, tr("未选择要删除的条目", "No item selected for deletion"), 244)
        return
    try:
        detail = _delete_selected(state, row)
    except (CliError, OSError) as exc:
        _set_msg(state, tr(f"删除失败：{exc}", f"Delete failed: {exc}"), 196)
        return
    except Exception as exc:  # noqa: BLE001 - a delete failure must not kill the TUI
        _set_msg(state, tr(f"删除失败：{exc}", f"Delete failed: {exc}"), 196)
        return
    _set_msg(state, tr(f"已删除：{_one_line(detail, 120)}", f"Deleted: {_one_line(detail, 120)}"), 46)
    _safe_refresh(state, force=True)


def _set_msg(state: PanelState, text: str, color: int = 244) -> None:
    # Build/storage errors can be long; let the ACTIONS box wrap them.
    state.message = _one_line(text, 600)
    state.message_color = color
    state.confirm_delete = False


def _rows_for(stack: str, *, force: bool = False) -> tuple[list[ListRow], str]:
    """Prefer the cache; fetch only when expired, then cache rows and error."""

    now = time.monotonic()
    cached = _rows_cache.get(stack)
    if cached and not force and now - cached[0] < _ROWS_TTL:
        return cached[1], cached[2]
    rows, error = _fetch_rows(stack)
    # Stamp after the fetch so a slow request is not already expired.
    _rows_cache[stack] = (time.monotonic(), rows, error)
    return rows, error


def _prefetch_rows() -> None:
    """Prefetch each stack's list so page entry and Tab switches hit the cache."""

    def work() -> None:
        names = ("e2b", "cube", "harbor", "agentenv")
        with concurrent.futures.ThreadPoolExecutor(max_workers=len(names)) as pool:
            list(pool.map(lambda name: _safe_prefetch(name), names))

    threading.Thread(target=work, daemon=True).start()


def _safe_prefetch(name: str) -> None:
    try:
        _rows_for(name)
    except Exception:  # noqa: BLE001
        pass


def _refresh(state: PanelState, *, force: bool = False) -> None:
    now = time.monotonic()
    # Always refresh on a stack switch; the 1s throttle must not keep old data.
    if (
        not force
        and state.last_fetch
        and now - state.last_fetch < 1.0
        and state.last_stack == state.stack
    ):
        return
    state.last_stack = state.stack
    state.availability = _probe_availability(force=force)
    state.rows, state.row_error = _rows_for(state.stack, force=force)
    if state.rows:
        state.cursor = min(state.cursor, len(state.rows) - 1)
    else:
        state.cursor = 0
    state.last_fetch = now


def _safe_refresh(state: PanelState, *, force: bool = False) -> None:
    """Refresh after an action without disrupting the page on unexpected failure."""

    try:
        _refresh(state, force=force)
    except Exception:  # noqa: BLE001 - keep the displayed list on refresh failure
        pass


def _selected(state: PanelState) -> ListRow | None:
    if not state.rows:
        return None
    if not 0 <= state.cursor < len(state.rows):
        return None
    return state.rows[state.cursor]


def _run_templates_loop() -> None:
    state = PanelState()
    _prefetch_rows()
    _refresh(state)
    render(state)

    while True:
        # Poll faster while a background task runs so elapsed progress refreshes.
        key = read_single_key(1.0 if state.pending else REFRESH_SECONDS)
        if key == "resize":
            render(state)
            continue
        _poll_pending(state)
        if state.flow is not None or state.confirm_delete:
            if key == "timeout":
                render(state)
                continue
            if key is None:
                render(state)
                continue
            if key == "esc":
                state.flow = None
                state.confirm_delete = False
                state.input_text = ""
                _set_msg(state, tr("已取消", "Cancelled"), 244)
            elif key in ("\x7f", "\x08"):
                state.input_text = state.input_text[:-1]
                state.message = ""
            elif key in ("", "\r", "\n"):
                if state.flow is not None:
                    _flow_advance(state)
                else:
                    _confirm_input(state)
            elif isinstance(key, str) and len(key) == 1 and key.isprintable():
                state.input_text += key
                state.message = ""
            render(state)
            continue
        if key is None or key in ("q", "Q", "esc"):
            return
        if key == "timeout":
            _refresh(state)
            render(state)
            continue

        if _handle_stack_key(state, key):
            # Tab / number switches use the cached list unless it expired.
            _refresh(state)
        elif key in ("up", "k", "K"):
            if state.rows:
                state.cursor = (state.cursor - 1) % len(state.rows)
        elif key in ("down", "j", "J"):
            if state.rows:
                state.cursor = (state.cursor + 1) % len(state.rows)
        elif key in ("r", "R"):
            _refresh(state, force=True)
            _set_msg(state, tr("已刷新", "Refreshed"), 46)
        elif key in (_flow_key(state.stack), _flow_key(state.stack).upper()):
            if state.pending is not None:
                _set_msg(
                    state,
                    tr("已有构建/推送任务进行中，请等待完成", "A build/push is already in progress; please wait"),
                    226,
                )
            else:
                state.flow = flow_for(state.stack)
                state.field_index = 0
                state.input_text = ""
                state.message = ""
        elif key in ("d", "D", "\x7f", "\x08"):
            row = _selected(state)
            if row is None or not row.key:
                _set_msg(state, tr("未选择要删除的条目", "No item selected for deletion"), 244)
            else:
                state.confirm_delete = True
                state.input_text = ""
                state.message = ""
        else:
            render(state)
            continue
        render(state)


def run_templates_tui() -> None:
    """Live management loop on the alternate screen."""

    if not sys.stdin.isatty() or not sys.stdout.isatty():
        raise CliError(
            tr(
                "模板 / Harbor 管理需要交互式终端",
                "Template / Harbor management requires an interactive terminal",
            )
        )
    # Reentrant when called from interactive_loop, which already holds the session.
    with alternate_screen():
        _run_templates_loop()
