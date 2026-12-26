"""Dedicated template-creation page."""

from __future__ import annotations

import shutil
import sys
import threading
import time
from dataclasses import dataclass, field

from ..core.bundle import default_bundle
from ..core.bundle_compat import load_bundle_compat
from ..core.errors import CliError
from ..engine import harbor_registry, template_agentenv, template_cube, template_e2b
from ..translations import tr
from ..style import box, fit, paint
from .loop import read_single_key


def _build_wait_hint(stack: str, elapsed: int) -> tuple[str, list[str]]:
    """Build wait-screen text and notes for the given stack."""

    if stack == "e2b":
        return (
            tr(f"构建中 · {elapsed}s", f"Building · {elapsed}s"),
            ["", tr("构建完成后显示结果", "The result is shown when the build completes")],
        )
    if stack == "agentenv":
        extra = ["", tr("超过 90s 通常表示 Docker Hub 超时", ">90s usually indicates a Docker Hub timeout")]
        if elapsed >= 90:
            extra.append(tr("请改用完整 Harbor 引用重试", "Retry with a full Harbor reference"))
        return (tr(f"拉取中 · {elapsed}s", f"Pulling · {elapsed}s"), extra)
    if stack == "cube":
        return (
            tr(f"构建中 · {elapsed}s", f"Building · {elapsed}s"),
            ["", tr("正在构建；完成后显示结果", "Build in progress; the result is shown when it completes")],
        )
    return (
        tr(f"运行中 · {elapsed}s", f"Running · {elapsed}s"),
        ["", tr("正在构建；完成后显示结果", "Build in progress; the result is shown when it completes")],
    )


@dataclass
class Field:
    key: str
    label: str
    default: str = ""
    hint: str = ""


@dataclass
class CreateFlow:
    stack: str
    fields: list[Field] = field(default_factory=list)
    values: dict[str, str] = field(default_factory=dict)
    action: object | None = None
    ok_title: str = ""


def _flow_for(stack: str) -> CreateFlow:
    """Describe the form and engine call for each stack."""

    if stack == "cube":
        flow = CreateFlow(
            stack=stack,
            fields=[
                Field("image", tr("镜像", "IMAGE"), template_cube.default_guest_image(),
                      tr("模板名按镜像自动生成；镜像须提供 49999/health",
                         "The template name is derived from the image; the image must expose 49999/health")),
            ],
            ok_title=tr("构建成功", "BUILD OK"),
        )
        flow.action = lambda v: template_cube.create_from_image(v["image"])
        return flow
    if stack == "e2b":
        flow = CreateFlow(
            stack=stack,
            fields=[
                Field("image", tr("镜像", "IMAGE"), template_e2b.default_build_image(),
                      tr("模板名按镜像自动生成；已存在的 ready 模板会跳过",
                         "The template name is derived from the image; existing ready templates are skipped")),
            ],
            ok_title=tr("构建成功", "BUILD OK"),
        )
        flow.action = lambda v: template_e2b.create_template(v["image"])
        return flow
    if stack == "agentenv":
        flow = CreateFlow(
            stack=stack,
            fields=[
                Field("image", tr("OCI 引用", "OCI REFERENCE"), template_agentenv.default_pull_image(),
                      tr("模板名按镜像自动生成；已存在的 ready 模板会跳过",
                         "The template name is derived from the image; existing ready templates are skipped")),
            ],
            ok_title=tr("构建成功", "BUILD OK"),
        )
        flow.action = lambda v: template_agentenv.pull_template(v["image"])
        return flow
    default_source = load_bundle_compat(
        default_bundle("agentenv")
    ).agentenv_template_image
    default_tag = default_source.rsplit(":", 1)[-1] if ":" in default_source else "latest"
    flow = CreateFlow(
        stack=stack,
        fields=[
            Field("source", tr("本地镜像", "LOCAL IMAGE"), default_source,
                  tr(f"已有本地镜像引用，例如 {default_source}", f"Existing local image reference, e.g. {default_source}")),
            Field("target", tr("仓库", "REPOSITORY"), "openeuler", tr("要推送到 Harbor 的仓库名", "Repository name to push to Harbor")),
            Field("tag", tr("标签", "TAG"), default_tag, tr(f"镜像标签（默认 {default_tag}）", f"Image tag (default {default_tag})")),
        ],
        ok_title=tr("推送成功", "PUSH OK"),
    )
    flow.action = lambda v: harbor_registry.push_image(
        v["source"], v["target"], tag=v.get("tag") or "latest"
    )
    return flow


def _metrics() -> tuple[int, str, int]:
    columns = shutil.get_terminal_size((100, 32)).columns
    width = max(60, min(120, columns - 4))
    indent = " " * max(0, (columns - width) // 2)
    return width, indent, max(20, width - 6)


def _draw(flow: CreateFlow, note: str = "", extra: list[str] | None = None) -> None:
    width, indent, content = _metrics()
    body = []
    for item in flow.fields:
        value = flow.values.get(item.key) or item.default or "(empty)"
        line = f"{item.label:<10}{value}"
        body.append(fit(line, content))
    block = box(tr("构建模板 · ", "BUILD TEMPLATE · ") + flow.stack.upper(), body, width)
    frame = [indent + paint(tr(f" 构建模板 · {flow.stack.upper()} ", f" Build template · {flow.stack.upper()} "), 231, bold=True)]
    frame.append(indent + paint("─" * width, 238))
    frame.extend(indent + line for line in block.splitlines())
    if extra:
        frame.extend(indent + paint(line, 226) for line in extra)
    hint = note or tr("Enter 构建 · q 取消", "Enter to build · q to cancel")
    frame.append(indent + paint(" " + hint, 244))
    sys.stdout.write("\033[H" + "\n".join(frame) + "\n\033[J")
    sys.stdout.flush()


def _ask_field(flow: CreateFlow, item: Field) -> bool:
    """Read one form field; return False when cancelled."""

    _draw(flow)
    default = flow.values.get(item.key) or item.default
    sys.stdout.write(f" {item.label} › ")
    if default:
        sys.stdout.write(f"[{default}] ")
    sys.stdout.flush()
    try:
        raw = input().strip()
    except (EOFError, KeyboardInterrupt):
        return False
    if raw.lower() in {"q", "quit", "cancel"}:
        return False
    if not raw:
        if not default:
            return False
        raw = default
    flow.values[item.key] = raw
    return True


def run_create_panel(stack: str) -> None:
    """Run the full-screen creation page."""

    flow = _flow_for(stack)
    for item in flow.fields:
        if not _ask_field(flow, item):
            _draw(flow, note=tr("已取消 · 按任意键返回", "Cancelled · press any key to return"))
            read_single_key(None)
            return
    outcome: dict = {}

    def run() -> None:
        try:
            outcome["result"] = flow.action(flow.values)  # type: ignore[operator]
        except Exception as exc:  # noqa: BLE001 - shown on the page
            outcome["error"] = exc

    thread = threading.Thread(target=run, daemon=True)
    started = time.time()
    thread.start()
    while thread.is_alive():
        elapsed = int(time.time() - started)
        note, extra = _build_wait_hint(flow.stack, elapsed)
        _draw(flow, note=note, extra=extra)
        # q leaves the wait screen; the background build keeps running
        key = read_single_key(1.0)
        if key == "resize":
            continue
        if key in {"q", "\x03"}:
            _draw(
                flow,
                note=tr("构建在后台继续 · 按任意键返回", "Build continues in the background · press any key to return"),
                extra=["", tr(f"已耗时 {elapsed}s", f"Elapsed {elapsed}s")],
            )
            read_single_key(None)
            return
    if "error" in outcome:
        err = outcome["error"]
        text = str(err) if isinstance(err, CliError) else f"{type(err).__name__}: {err}"
        _show_result(flow, text, ok=False)
        return
    result = outcome.get("result")
    first = (result or "").splitlines()[0] if result else tr("完成", "Done")
    _show_result(flow, str(first), ok=True)


def _show_result(flow: CreateFlow, text: str, *, ok: bool) -> None:
    width, indent, content = _metrics()
    title = flow.ok_title if ok else tr("构建失败", "BUILD FAILED")
    raw = " ".join(str(text or "").split())
    chunks = [raw[index : index + content] for index in range(0, len(raw), content)][:8]
    frame = [indent + paint(f" Build template · {flow.stack.upper()} ", 231, bold=True)]
    frame.append(indent + paint("─" * width, 238))
    frame.extend(indent + line for line in box(title, chunks or [tr("（无详情）", "(no details)")], width).splitlines())
    frame.append(indent + paint(tr(" 按任意键返回模板列表 ", " Press any key to return to the template list "), 244))
    sys.stdout.write("\033[H" + "\n".join(frame) + "\n\033[J")
    sys.stdout.flush()
    read_single_key(None)
