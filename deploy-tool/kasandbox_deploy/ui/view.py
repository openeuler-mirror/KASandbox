"""Responsive terminal dashboard and optional-component rendering."""

from __future__ import annotations

import datetime as dt
import os
import platform
import shutil
import socket
import sys
from collections.abc import Sequence

from ..core.env import local_addresses, os_release, platform_machine
from ..core.inventory import node_health
from ..products import install_product_defs, manage_product_defs
from ..style import (
    HOST_LOGO, KASANDBOX_COLOR, KASANDBOX_LOGO, PRODUCT_LINE, box, center, fit, kv_line,
    package_display, paint, terminal_heading, visible_width,
    wrap_text,
)
from ..core.state import StateStore
from ..translations import current_language, tr
from .dashboard import DashboardService


def format_hugepages(inventory: dict[str, str]) -> str:
    """Format hugepage counts as readable capacity; unconfigured returns "not configured"."""

    try:
        total = int(inventory.get("hugepages_total") or 0)
        free = int(inventory.get("hugepages_free") or 0)
        size_kb = int(inventory.get("hugepages_size_kb") or 0)
    except (TypeError, ValueError):
        return "-"
    if total <= 0 or size_kb <= 0:
        return tr("未配置", "not configured")
    total_mib = total * size_kb / 1024
    free_mib = free * size_kb / 1024
    free_label = tr("空闲", "free")
    if total_mib >= 1024:
        return f"{total_mib / 1024:.1f} GiB ({free_label} {free_mib / 1024:.1f} GiB)"
    return f"{total_mib:.0f} MiB ({free_label} {free_mib:.0f} MiB)"


def product_install_label(
    installed: bool,
    run_status: str,
    *,
    panel: str = "install",
) -> tuple[str, int]:
    """Home page status label; failures override installed state."""

    if panel == "manage":
        if installed:
            return tr("就绪", "READY"), 46
        return tr("不可用", "UNAVAILABLE"), 244
    if run_status == "running":
        return tr("进行中", "IN PROGRESS"), 45
    if run_status == "rollback-required":
        return tr("需恢复", "NEEDS RECOVERY"), 196
    if run_status == "interrupted":
        return tr("已中断", "INTERRUPTED"), 220
    if run_status == "failed":
        return tr("失败", "FAILED"), 196
    if installed:
        return tr("已安装", "INSTALLED"), 46
    return tr("未安装", "NOT INSTALLED"), 250


def render_optional_picker(
    components: Sequence[object],
    selected: set[str],
    cursor: int,
    width: int = 80,
    *,
    indent: int = 0,
) -> list[str]:
    """Render optional-component checkboxes with the current item marked by ``›``."""

    lines: list[str] = []
    for index, component in enumerate(components):
        marker = "›" if index == cursor else " "
        checked = "✓" if component.id in selected else " "
        head = (
            f" {marker} [{checked}] "
            + paint(f"{component.label:<16}", 231, bold=index == cursor)
        )
        description = component.description
        if current_language() == "en":
            description = getattr(component, "description_en", "") or description
        text = f"{head}{description}"
        limit = max(8, width - 4)
        for offset, part in enumerate(wrap_text(text, limit)):
            lines.append((" " * (indent + 4) if offset else " " * (indent + 2)) + part)
    return lines


def _terminal_size(default: tuple[int, int] = (100, 32)) -> tuple[int, int]:
    """Return the live TTY size, ignoring stale COLUMNS/LINES overrides."""

    fallback = shutil.get_terminal_size(default)
    if not (os.environ.get("COLUMNS") or os.environ.get("LINES")):
        return fallback.columns, fallback.lines
    try:
        live = os.get_terminal_size(sys.stdout.fileno())
    except (OSError, ValueError):
        return fallback.columns, fallback.lines
    if live.columns > 0 and live.lines > 0:
        return live.columns, live.lines
    return fallback.columns, fallback.lines


class HomeView:
    def __init__(self, service: DashboardService) -> None:
        self.service = service
        self.detail_scroll_limit = 0
        self._last_terminal_size: tuple[int, int] | None = None

    def render(
        self,
        state: StateStore,
        selected_product: int = 0,
        selected_action: int = 0,
        *,
        selected_node: int = 0,
        selected_manage: int = 0,
        focus: str = "products",
        action_source: str = "products",
        refresh_tail: int | None = None,
        in_place: bool = False,
        detail_offset: int = 0,
        clear: bool = False,
    ) -> int:
        """Repaint a frame sized to the current terminal."""
        columns, rows = _terminal_size()
        size = (columns, rows)
        size_changed = self._last_terminal_size is not None and size != self._last_terminal_size
        self._last_terminal_size = size
        # Clear once after a resize so old-frame residue is removed.
        clear = clear or size_changed
        width = min(110, max(8, columns - 2))
        interactive = sys.stdout.isatty()
        indent = " " * max(0, (columns - width) // 2)
        products = install_product_defs()
        selected_index = selected_product % len(products)
        product = products[selected_index]
        installed = self.service.installed(str(product["id"]))
        # Use the full host logo when width and height allow; otherwise a compact title.
        host_logo_fits = (
            width >= max(map(visible_width, HOST_LOGO)) + 2 and rows >= 24
        )
        if host_logo_fits:
            headers = [
                paint(center(line, width), KASANDBOX_COLOR, bold=True)
                for line in HOST_LOGO
            ]
        else:
            compact_title = (
                paint("openEuler", 250, bold=True)
                + "  ·  "
                + terminal_heading(tr("部署与运维", "Deployment & Operations"))
            )
            headers = [center(compact_title, width)]
        kasandbox_logo_width = max(map(visible_width, KASANDBOX_LOGO))
        # Show the second logo only when the terminal is tall enough.
        show_kasandbox = width >= kasandbox_logo_width and (
            rows >= 37 if host_logo_fits else rows >= 35
        )
        if show_kasandbox:
            headers.extend(
                paint(center(line, width), KASANDBOX_COLOR, bold=True)
                for line in KASANDBOX_LOGO
            )
        headers.append(paint(center(PRODUCT_LINE, width), KASANDBOX_COLOR))

        cluster = self.service.cluster()
        nodes, pods = cluster if cluster else ([], [])
        selected_node = selected_node % len(nodes) if nodes else 0
        inventories = self.service.probe(nodes) if nodes else {}
        node = nodes[selected_node] if nodes else {}
        if nodes:
            inventory = inventories.get(node["name"], {
                key: node.get(key, "unknown") for key in ("os", "kernel", "arch")
            })
        else:
            inventory = self.service.local_node_inventory()

        buttons_active = focus in ("products", "actions") and action_source == "products"
        primary = tr("重装", "Reinstall") if installed else tr("安装", "Install")
        actions = [
            paint(f"[ {primary} ]", 51 if buttons_active and selected_action == 0 else 250, bold=buttons_active and selected_action == 0),
        ]
        if installed:
            actions.append(paint(
                tr("[ 卸载 ]", "[ Uninstall ]"),
                51 if buttons_active and selected_action == 1 else 250,
                bold=buttons_active and selected_action == 1,
            ))
        product_lines = self._product_lines(
            state, products, selected_index, focus, width - 4, inventory, actions=actions
        )

        manage_defs = manage_product_defs()
        manage_labels = {
            "templates": tr("模板 / Harbor", "Templates"),
            "monitor": tr("沙箱监控", "Sandbox Monitor"),
            "benchmark": tr("基准测试", "Benchmark"),
        }
        labels = [manage_labels.get(str(item["id"]), str(item["label"])) for item in manage_defs]
        labels += [manage_labels["monitor"], manage_labels["benchmark"]]
        manage_lines = []
        if manage_defs:
            for index, label in enumerate(labels):
                selected = focus == "manage" and index == selected_manage
                if selected:
                    manage_lines.append(
                        "›" + paint(f" [{index + 1}]  {label}", 231, bold=True)
                    )
                else:
                    manage_lines.append(paint(f"  [{index + 1}]  {label}", 250))
        cluster_lines = self._node_lines(nodes, pods, inventories, selected_node, focus, width - 4)
        environment_lines = self._environment_lines(node, inventory, width - 4)

        hints = {
            "products": (tr("↑↓ 移动  ←→ 切换按钮  Enter 选择", "↑↓ Move  ←→ Switch button  Enter Select"), tr("I 安装  U 卸载", "I Install  U Uninstall")),
            "actions": (tr("←→ 切换  Enter 选择", "←→ Switch  Enter Select"), tr("Esc 返回", "Esc Back")),
            "manage": (tr("↑↓ 移动  Enter 选择", "↑↓ Move  Enter Select"), ""),
            "nodes": (tr("↑↓ 切换节点", "↑↓ Switch node"), ""),
            "environment": (tr("↑↓ 浏览单机信息", "↑↓ Scroll node info"), ""),
        }
        main_hint, extra_hint = hints.get(focus, hints["products"])
        shortcuts = tr("Tab 切换  L 中/EN  R 刷新  Q 退出", "Tab Switch  L 中/EN  R Refresh  Q Quit")
        footer_hints = "  ".join(part for part in (main_hint, extra_hint, shortcuts) if part)
        # Footer: clock left, hints right; fall back to shorter hints to fit the width.
        clock = dt.datetime.now().strftime("%Y-%m-%d %H:%M:%S")
        clock_text = f" {clock}"
        hint_candidates = (
            footer_hints,
            f"{main_hint}  {shortcuts}",
            "↑↓  Enter  Tab  L  R  Q",
            "Tab L R Q",
        )

        def _footer_line(hint: str) -> str:
            gap = max(1, width - visible_width(clock_text) - visible_width(hint))
            return paint(clock_text, 244) + " " * gap + paint(hint, 51, bold=True)

        footer = ""
        for hint in hint_candidates:
            candidate = _footer_line(hint)
            if visible_width(candidate) <= width:
                footer = candidate
                break
        if not footer:
            footer = fit(paint(clock_text, 244), width)

        panels = {
            "nodes": ("KUBERNETES", cluster_lines),
            "environment": (tr("当前环境", "CURRENT ENVIRONMENT"), environment_lines),
            "products": (tr("安装", "INSTALL"), product_lines),
        }
        if manage_lines:
            panels["manage"] = (tr("功能", "FUNCTIONS"), manage_lines)
        shown = {key: box(title, body, width).splitlines() for key, (title, body) in panels.items()}
        self.detail_scroll_limit = 0
        if interactive:
            budget = max(1, rows - len(headers) - 2)
            if sum(map(len, shown.values())) > budget:
                active_panel = focus if focus in panels else "products"
                title, body = panels[active_panel]
                anchor = {
                    "nodes": selected_node, "manage": selected_manage,
                    "actions": selected_index,
                    "environment": detail_offset,
                }.get(focus, selected_product)
                room = max(1, budget - 2)
                max_start = max(0, len(body) - room)
                if focus == "environment":
                    self.detail_scroll_limit = max_start
                start = min(anchor, max_start)
                visible = body[start:start + room]
                active_lines = box(title, visible, width).splitlines() if budget >= 3 else visible
                remaining = budget - len(active_lines)
                visible_panels = {}
                for key, block in shown.items():
                    if key == active_panel:
                        visible_panels[key] = active_lines
                    elif len(block) <= remaining:
                        visible_panels[key] = block
                        remaining -= len(block)
                shown = visible_panels
        lines = [*headers, *(line for block in shown.values() for line in block)]
        if interactive:
            lines = lines[:max(0, rows - 2)]
            lines.append(fit(footer, width))
        frame = "\n".join(indent + fit(line, width).rstrip() for line in lines)
        if interactive:
            # Vertically center the page, leaving one spare row so the last line cannot scroll.
            semantic_height = len(lines)
            calculated = max(0, (rows - semantic_height) // 2)
            top_padding = min(calculated, max(0, rows - semantic_height - 1))
            # Clear each line to its end; on resize, clear the whole screen to drop reflow residue.
            prefix = "\033[2J\033[H" if clear else "\033[H"
            padding = "\033[K\n" * top_padding
            body = "\n".join(
                indent + fit(line, width).rstrip() + "\033[K" for line in lines
            )
            sys.stdout.write(prefix + padding + body + "\033[J")
        else:
            print(frame)
        sys.stdout.flush()
        return len(lines)

    def _product_lines(
        self,
        state,
        products,
        selected,
        focus,
        width: int,
        inventory: dict[str, str],
        *,
        actions: Sequence[str] = (),
    ) -> list[str]:
        rows: list[tuple[str, str, bool]] = []
        for index, product in enumerate(products):
            product_id = str(product["id"])
            installed = self.service.installed(product_id)
            active = index == selected and focus in ("products", "actions")
            run_status = state.run_status(product_id)
            label, color = product_install_label(installed, run_status)
            prefix = f"{'›' if active else ' '} [{index + 1}]  {product['label']}"
            package = str(product.get("package") or "")
            raw_version = inventory.get(f"package_{package}", "unknown")
            version = package_display(str(product["label"]), raw_version)
            # Middle column: installed shows the version; abnormal or missing installs show status.
            abnormal = run_status in (
                "running", "rollback-required", "interrupted", "failed",
            )
            if installed and not abnormal:
                # Installed shows the version; unprobeable version shows "Unknown version".
                if version == tr("未安装", "Not installed"):
                    middle = paint(tr("版本未知", "Unknown version"), 250)
                else:
                    middle = paint(version, 250)
            else:
                middle = paint(label, color)
            rows.append((prefix, middle, active))

        prefix_width = max((visible_width(prefix) for prefix, *_ in rows), default=0)
        # Right-align the button group; fixed slots keep buttons from shifting between products.
        target = max(0, width - 3)
        primary_slot = max(
            visible_width(tr("[ 重装 ]", "[ Reinstall ]")),
            visible_width(tr("[ 安装 ]", "[ Install ]")),
        )
        uninstall_slot = visible_width(tr("[ 卸载 ]", "[ Uninstall ]"))
        primary_text = actions[0] if actions else ""
        uninstall_text = actions[1] if len(actions) > 1 else ""
        button_group = (
            fit(primary_text, primary_slot)
            + "  "
            + (fit(uninstall_text, uninstall_slot) if uninstall_text else " " * uninstall_slot)
        )
        buttons = "  " + button_group if actions else ""
        lines: list[str] = []
        for index, (prefix, middle, active) in enumerate(rows):
            if active:
                option = fit(prefix[0] + paint(prefix[1:], 231, bold=True), prefix_width)
            else:
                option = fit(paint(prefix, 250), prefix_width)
            if index == selected and buttons:
                available = target - prefix_width - 2 - visible_width(buttons)
                if available >= 1:
                    left = option + "  " + fit(middle, available) + buttons
                else:
                    left = fit(option + "  " + middle + buttons, target)
            else:
                left = fit(option + "  " + middle, target)
            lines.append(fit(left, target))
        return lines

    @staticmethod
    def _node_lines(nodes, pods, inventories, selected_node: int, focus: str, width: int) -> list[str]:
        if not nodes:
            return [paint(tr("Kubernetes API 不可用", "Kubernetes API unavailable"), 196, bold=True)]
        prefix_width = max(4, width - 10)
        lines = []
        for index, node in enumerate(nodes):
            selected = index == selected_node
            status, color = node_health(node, inventories.get(node["name"], {}))
            status_text = {
                "Ready": tr("就绪", "Ready"),
                "NotReady": tr("未就绪", "NotReady"),
                "SchedulingDisabled": tr("禁止调度", "SchedulingDisabled"),
                "ProbeFailed": tr("探测失败", "ProbeFailed"),
            }.get(status, status)
            marker = "›" if selected and focus == "nodes" else " "
            prefix = f" {marker} {node['name']}  {node.get('address', '-')}  {node.get('version', '-')}"
            status_limit = max(4, width - 3 - visible_width(status_text))
            lines.append(fit(prefix, status_limit) + paint(status_text, color, bold=True))
        lines.append(paint("─" * width, 240))
        groups: dict[str, list[int]] = {}
        for pod in pods:
            if pod["node"] != nodes[selected_node]["name"]:
                continue
            counts = groups.setdefault(pod["namespace"], [0, 0, 0])
            ready = pod["ready"].split("/", 1)
            counts[0] += len(ready) == 2 and ready[0] == ready[1] and pod["status"] == "Running"
            counts[1] += 1
            counts[2] += pod.get("reason") in ("CrashLoopBackOff", "Error", "ImagePullBackOff", "ErrImagePull")
        label_width = min(max(map(len, groups), default=0), max(1, prefix_width - 12))
        for namespace, (ready, total, failed) in sorted(groups.items()):
            healthy = ready == total and not failed
            status, color = (
                (tr("就绪", "Ready"), 46)
                if healthy
                else (tr("未就绪", "NotReady"), 196 if failed else 226)
            )
            prefix = f"   {fit(namespace, label_width)}  {paint(f'{ready}/{total}', color)}"
            status_text = status
            status_limit = max(4, width - 3 - visible_width(status_text))
            lines.append(fit(prefix, status_limit) + paint(status_text, color, bold=True))
        if not groups:
            lines.append(paint("   " + tr("所选节点无 Pod", "No pods on selected node"), 244))
        return lines

    @staticmethod
    def _environment_lines(node, inventory, width: int) -> list[str]:
        def gib(key: str) -> str:
            value = inventory.get(key, "-")
            return f"{int(value) // 1024} GiB" if value.isdigit() else "-"

        model = (inventory.get("cpu_model") or "").strip()
        if model.lower() in ("", "-", "unknown", "aarch64", "arm64", "x86_64"):
            model = tr("未知", "Unknown")
        left = [
            ("IP", node.get("address", "-") if node else next(iter(local_addresses()), "-")),
            (tr("主机名", "Hostname"), node.get("name") or socket.gethostname()),
            (tr("系统", "System"), inventory.get("os") or os_release().get("PRETTY_NAME", platform.system())),
            (tr("内核", "Kernel"), inventory.get("kernel") or platform.release()),
            (tr("机型", "Machine model"), model),
        ]
        right = [
            (tr("架构", "Architecture"), inventory.get("arch") or platform_machine()),
            (tr("CPU 核数", "CPU cores"), inventory.get("cpu", "-")),
            (tr("内存", "Memory"), gib("memory_mb")),
            (tr("磁盘可用", "Disk free"), gib("disk_free_mb")),
            (tr("大页", "Hugepages"), format_hugepages(inventory)),
        ]
        if width < 66:
            return [
                chunk
                for label, value in left + right
                for chunk in wrap_text(
                    kv_line(
                        label, value, width=14, color=250,
                        label_color=None,
                    ),
                    width,
                )
            ]
        column = (width - 3) // 2
        return [
            fit(
                kv_line(
                    *first, width=14, color=250,
                    label_color=None,
                ),
                column,
            )
            + " " + paint("│", 240)
            + " "
            + fit(
                kv_line(
                    *second, width=14, color=250,
                    label_color=None,
                ),
                width - column - 3,
            )
            for first, second in zip(left, right)
        ]
