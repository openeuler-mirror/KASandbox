"""Keyboard input handling and the interactive loop."""

from __future__ import annotations

import os
import select
import shutil
import signal
import sys
import threading
from collections.abc import Sequence
from contextlib import contextmanager

from ..actions import command_install, command_uninstall
from ..core.bundle import default_bundle
from ..core.errors import CliError
from ..core.state import StateStore
from ..translations import toggle_language, tr
from ..options import InstallOptions, UninstallOptions
from ..products import (
    ProductUnavailableError,
    install_product_defs,
    manage_product_defs,
    product_definition,
)
from ..style import fit, paint, section_rule, terminal_heading, terminal_width
from .view import render_optional_picker
from .dashboard import DashboardService
from .view import HomeView

HOME_REFRESH_SECONDS = 5.0
#: SIGWINCH self-pipe: wakes a blocked key read on resize so the page repaints.
_RESIZE_READ: int | None = None
_RESIZE_WRITE: int | None = None


def _resize_pipe() -> int | None:
    """Install the SIGWINCH handler; return the self-pipe read end."""

    global _RESIZE_READ, _RESIZE_WRITE
    if _RESIZE_READ is not None:
        return _RESIZE_READ
    if threading.current_thread() is not threading.main_thread():
        return None
    if not hasattr(signal, "SIGWINCH"):
        return None
    read_fd, write_fd = os.pipe()
    os.set_blocking(read_fd, False)
    os.set_blocking(write_fd, False)

    def _on_resize(_signum, _frame):
        try:
            os.write(write_fd, b"w")
        except OSError:
            pass

    try:
        signal.signal(signal.SIGWINCH, _on_resize)
    except (OSError, ValueError):
        os.close(read_fd)
        os.close(write_fd)
        return None
    _RESIZE_READ, _RESIZE_WRITE = read_fd, write_fd
    return read_fd


def _drain_resize(fd: int) -> None:
    try:
        while os.read(fd, 64):
            pass
    except OSError:
        pass


def _home_focus_order(*, has_nodes: bool, has_manage: bool) -> list[str]:
    """Home Tab order: Install Options → Manage → Kubernetes."""

    order = ["products"]
    if has_manage:
        order.append("manage")
    if has_nodes:
        order.append("nodes")
    return order


def _next_home_focus(focus: str, *, has_nodes: bool, has_manage: bool) -> str:
    order = _home_focus_order(has_nodes=has_nodes, has_manage=has_manage)
    current = focus if focus in order else "products"
    return order[(order.index(current) + 1) % len(order)]


def read_single_key(timeout: float | None = None) -> str | None:
    if not sys.stdin.isatty():
        return None
    import termios
    import tty

    fd = sys.stdin.fileno()
    previous = termios.tcgetattr(fd)
    resize = _resize_pipe()
    watch = [fd] + ([resize] if resize is not None else [])
    try:
        tty.setraw(fd, termios.TCSANOW)
        if resize is not None:
            ready, _, _ = select.select(watch, [], [], timeout)
            if resize in ready:
                _drain_resize(resize)
                if fd not in ready:
                    return "resize"
            if timeout is not None and not ready:
                return "timeout"
        elif timeout is not None:
            ready, _, _ = select.select([fd], [], [], timeout)
            if not ready:
                return "timeout"
        head = os.read(fd, 1)
        if not head or head == b"\x04":
            return None
        if head == b"\x03":
            raise KeyboardInterrupt
        if head != b"\x1b":
            # Consume non-ASCII input (e.g. CJK IME) as UTF-8 and return an ignored sentinel.
            if head[0] >= 0x80:
                expected = 2 if head[0] < 0xC0 else 3 if head[0] < 0xE0 else 4 if head[0] < 0xF0 else 1
                for _ in range(max(0, expected - 1)):
                    ready, _, _ = select.select([fd], [], [], 0.05)
                    if not ready:
                        break
                    if not os.read(fd, 1):
                        break
                return "ignore"
            return head.decode("ascii", errors="ignore") or "ignore"
        suffix = bytearray()
        for _ in range(2):
            ready, _, _ = select.select([fd], [], [], 0.05)
            if not ready:
                return "esc"
            char = os.read(fd, 1)
            if not char:
                return "esc"
            suffix.extend(char)
        if suffix[:1] in (b"[", b"O"):
            return {ord("A"): "up", ord("B"): "down", ord("C"): "right", ord("D"): "left"}.get(
                suffix[1], "esc"
            )
        return "esc"
    finally:
        termios.tcsetattr(fd, termios.TCSADRAIN, previous)


def clear_screen() -> None:
    """Clear the screen before an install/uninstall page starts."""

    if sys.stdout.isatty():
        sys.stdout.write("\033[2J\033[H")
        sys.stdout.flush()


@contextmanager
def alternate_screen():
    sys.stdout.write("\033[?1049h\033[?25l\033[H\033[2J")
    sys.stdout.flush()
    try:
        yield
    finally:
        sys.stdout.write("\033[?25h\033[?1049l")
        sys.stdout.flush()


def home_loop(
    state: StateStore,
    service: DashboardService,
    view: HomeView,
    *,
    refresh: bool = True,
) -> str:
    """Home page interaction loop; ``refresh=False`` reuses probes after read-only subpages."""

    state.reload()
    if refresh:
        service.invalidate(refresh_environment=True, refresh_packages=True)
        service.refresh_installed()
    install_defs = install_product_defs()
    manage_defs = manage_product_defs()
    manage_actions = [f"manage:{item['id']}" for item in manage_defs]
    if manage_actions:
        manage_actions.extend(("monitor:all", "benchmark:cube"))
    selected_product = selected_manage = selected_action = selected_node = 0
    detail_offset = 0

    def node_count() -> int:
        cluster = service.cluster()
        return len(cluster[0]) if cluster else 0

    nodes = node_count()
    # Default focus to the Kubernetes nodes on entry and on return.
    focus = "nodes" if nodes else "products"
    clear_next = False
    # Install the resize pipe before the first frame so a startup resize is not lost.
    _resize_pipe()
    while True:
        view.render(
            state, selected_product, selected_action,
            selected_node=selected_node, selected_manage=selected_manage, focus=focus,
            detail_offset=detail_offset, clear=clear_next,
        )
        clear_next = False
        key = read_single_key(HOME_REFRESH_SECONDS)
        if key is None or key in ("q", "Q"):
            return "quit"
        if key in ("l", "L"):
            toggle_language()
            detail_offset = 0
            continue
        if key == "esc":
            if focus in ("actions", "environment"):
                focus = "products"
                continue
            return "quit"
        if key == "resize":
            # Resize: clear and repaint at the new size on the next frame.
            clear_next = True
            continue
        if key in ("timeout", "r", "R"):
            state.reload()
            manual = key != "timeout"
            service.invalidate(refresh_environment=manual, refresh_packages=manual)
            if manual:
                service.refresh_installed()
            nodes = node_count()
            selected_node = selected_node % nodes if nodes else 0
            if not nodes and focus == "nodes":
                focus = "products"
            continue
        if key == "\t":
            focus = _next_home_focus(
                "products" if focus == "actions" else focus,
                has_nodes=bool(nodes), has_manage=bool(manage_actions),
            )
            selected_action = 0
            continue
        if key in ("m", "M") and manage_actions:
            focus = "manage"
            continue
        if key in ("up", "down", "j", "J", "k", "K"):
            delta = -1 if key in ("up", "k", "K") else 1
            if focus == "nodes" and nodes:
                selected_node = (selected_node + delta) % nodes
            elif focus == "manage":
                selected_manage = (selected_manage + delta) % len(manage_actions)
            elif focus == "environment":
                detail_offset = max(0, min(detail_offset + delta, view.detail_scroll_limit))
            else:
                selected_product = (selected_product + delta) % len(install_defs)
                selected_action = 0
            continue
        if key in ("1", "2", "3", "4", "5"):
            index = int(key) - 1
            if focus == "manage" and index < len(manage_actions):
                selected_manage = index
            elif index < len(install_defs):
                selected_product = index
                selected_action = 0
                focus = "products"
            continue
        if focus == "manage" and key in ("\r", "\n"):
            return manage_actions[selected_manage]
        if focus not in ("products", "actions"):
            continue
        product_id = str(install_defs[selected_product]["id"])
        if key in ("i", "I"):
            return f"install:{product_id}"
        if key in ("u", "U") and service.installed(product_id):
            return f"uninstall:{product_id}"
        if focus in ("products", "actions") and key in ("left", "right") and service.installed(product_id):
            # Left/right switches the action on an installed product; default is install/reinstall.
            selected_action = 1 if key == "right" else 0
        if key in ("\r", "\n"):
            # Enter runs the highlighted action: install/reinstall, or uninstall after selecting it.
            if selected_action == 1 and service.installed(product_id):
                return f"uninstall:{product_id}"
            return f"install:{product_id}"


def toggle_selection(
    components: Sequence[object], selected: set[str], cursor: int
) -> set[str]:
    """Toggle the current item's checked state."""

    if not components:
        return selected
    target = components[cursor % len(components)].id
    updated = set(selected)
    if target in updated:
        updated.remove(target)
    else:
        updated.add(target)
    return updated


class InlineOptionalPicker:
    """Selection screen that leaves the installation transcript intact."""

    def __init__(
        self,
        components: Sequence[object],
        *,
        heading: str | None = None,
        context_lines: Sequence[str] = (),
        trailing_lines: Sequence[str] = (),
        confirm: bool = False,
        inline: bool = False,
        page_indent: int = 0,
    ) -> None:
        self.components = list(components)
        self.selected = {c.id for c in self.components if c.default}
        self.cursor = 0
        self.heading = heading
        self.context_lines = list(context_lines)
        self.trailing_lines = list(trailing_lines)
        self.confirm = confirm
        self.page_indent = page_indent
        # Install draws selection on the normal screen to keep one page sequence.
        self.inline = (inline or bool(heading)) and sys.stdout.isatty()

    def _inline_footer(self) -> str:
        if self.confirm:
            footer = tr(
                "↑↓ 移动 · Space 切换 · Enter 确认组件 · Esc 取消",
                "↑↓ Move · Space Toggle · Enter Confirm · Esc Cancel",
            )
        else:
            footer = tr("↑↓ 移动 · Space 切换 · Enter 选择 · Esc 取消", "↑↓ Move · Space Toggle · Enter Select · Esc Cancel")
        if terminal_width() < 51:
            footer = "↑↓  Space  Enter  Esc"
        return " " * self.page_indent + footer

    def _inline_lines(self) -> list[str]:
        width = terminal_width()
        choices = render_optional_picker(
            self.components,
            self.selected,
            self.cursor,
            width,
            indent=max(0, self.page_indent - 1),
        )
        return [fit(line, width).rstrip() for line in [*choices, self._inline_footer()]]

    def _inline_redraw(self, *, first: bool) -> None:
        lines = self._inline_lines()
        if first:
            sys.stdout.write("\n".join(lines))
        else:
            # Cursor sits at the footer end; move up and repaint the component lines in place.
            sys.stdout.write(f"\033[{max(0, len(lines) - 1)}A\r\033[J" + "\n".join(lines))
        sys.stdout.flush()

    def _choose_inline(self) -> list[str] | None:
        width = terminal_width()
        if self.heading:
            header = [
                self.heading,
                *self.context_lines,
                *self.trailing_lines,
                section_rule(tr("可选组件", "OPTIONAL COMPONENTS"), width, indent=self.page_indent),
            ]
        else:
            header = [section_rule(tr("可选组件", "OPTIONAL COMPONENTS"), width, indent=self.page_indent)]
        for line in header:
            sys.stdout.write(fit(line, width).rstrip() + "\n")
        sys.stdout.flush()
        self._inline_redraw(first=True)
        while True:
            key = read_single_key()
            if key == "resize":
                self._inline_redraw(first=False)
                continue
            if key in (None, "q", "Q", "esc"):
                sys.stdout.write("\n")
                sys.stdout.flush()
                return None
            if key in ("up", "k", "K"):
                self.cursor = (self.cursor - 1) % len(self.components)
            elif key in ("down", "j", "J"):
                self.cursor = (self.cursor + 1) % len(self.components)
            elif key == " ":
                self.selected = toggle_selection(self.components, self.selected, self.cursor)
            elif key in ("\r", "\n"):
                sys.stdout.write("\n")
                sys.stdout.flush()
                return [c.id for c in self.components if c.id in self.selected]
            else:
                continue
            self._inline_redraw(first=False)

    def _redraw(self) -> None:
        columns, rows = shutil.get_terminal_size((100, 32))
        width = terminal_width()
        choices = render_optional_picker(self.components, self.selected, self.cursor, width)
        if self.heading:
            header = [
                self.heading,
                *self.context_lines,
                section_rule(tr("可选组件", "OPTIONAL COMPONENTS"), width, indent=self.page_indent),
            ]
        else:
            header = [terminal_heading(tr("可选组件", "OPTIONAL COMPONENTS"))]
        max_choices = max(1, rows - len(header) - len(self.trailing_lines) - 2)
        if len(choices) > max_choices:
            cursor_line = next((i for i, line in enumerate(choices) if "› [" in line), 0)
            start = min(cursor_line, max(0, len(choices) - max_choices))
            choices = choices[start:start + max_choices]
        if self.confirm:
            footer = tr(
                "↑↓ 移动 · Space 切换 · Enter 确认组件 · Esc 取消",
                "↑↓ Move · Space Toggle · Enter Confirm · Esc Cancel",
            )
        else:
            footer = tr("↑↓ 移动 · Space 切换 · Enter 选择 · Esc 取消", "↑↓ Move · Space Toggle · Enter Select · Esc Cancel")
        if width < 51:
            footer = "↑↓  Space  Enter  Esc"
        lines = [*header, *choices, *self.trailing_lines, footer]
        draw_frame([fit(line, width).rstrip() for line in lines], rows=rows, columns=columns, tag="optional")

    def choose(self) -> list[str] | None:
        if not self.components:
            return []
        if self.inline:
            return self._choose_inline()
        self._redraw()
        while True:
            key = read_single_key()
            if key == "resize":
                self._redraw()
                continue
            if key in (None, "q", "Q", "esc"):
                return None
            if key in ("up", "k", "K"):
                self.cursor = (self.cursor - 1) % len(self.components)
            elif key in ("down", "j", "J"):
                self.cursor = (self.cursor + 1) % len(self.components)
            elif key == " ":
                self.selected = toggle_selection(self.components, self.selected, self.cursor)
            elif key in ("\r", "\n"):
                return [c.id for c in self.components if c.id in self.selected]
            else:
                continue
            self._redraw()


def pick_optional_components(
    components: Sequence[object],
    *,
    heading: str | None = None,
    context_lines: Sequence[str] = (),
    trailing_lines: Sequence[str] = (),
    confirm: bool = False,
    inline: bool = False,
    page_indent: int = 0,
) -> list[str] | None:
    picker = InlineOptionalPicker(
        components,
        heading=heading,
        context_lines=context_lines,
        trailing_lines=trailing_lines,
        confirm=confirm,
        inline=inline,
        page_indent=page_indent,
    )
    if not sys.stdin.isatty() or not sys.stdout.isatty() or picker.inline:
        return picker.choose()
    with alternate_screen():
        return picker.choose()


def wait_for_enter(message: str | None = None, *, indent: int = 0) -> None:
    if not sys.stdin.isatty():
        return
    text = message or tr("按 Enter 返回主页面", "Press Enter to return to home")
    try:
        input(f"\n{' ' * indent}{paint(text, 231, bold=True)} ")
    except (EOFError, KeyboardInterrupt):
        pass


#: Top padding cache per page: (columns, rows, page tag) → last centering padding.
#: Reusing the old padding avoids vertical jumps when content grows.
_FRAME_PAD_CACHE: dict[tuple[int, int, str], int] = {}


def draw_frame(lines: list[str], *, rows: int, columns: int, tag: str) -> None:
    """Repaint one frame with absolute positioning (no full-screen clear)."""

    if not sys.stdout.isatty():
        print("\n".join(lines))
        return
    # Never scroll the alternate screen while repainting. Preserve the navigation line.
    limit = max(1, rows - 1)
    if len(lines) > limit:
        lines = [*lines[:limit - 1], lines[-1]]
    lines = [fit(line, max(1, columns - 1)).rstrip() for line in lines]
    key = (columns, rows, tag)
    ideal = min(max(0, (rows - len(lines)) // 2), max(0, rows - len(lines) - 1))
    padding = _FRAME_PAD_CACHE.get(key)
    # Keep old padding for ±1 line changes; re-center only on larger changes.
    if padding is None or abs(padding - ideal) > 1:
        padding = ideal
        _FRAME_PAD_CACHE[key] = padding
    # Keep the last line off the bottom edge so a newline cannot scroll the frame.
    padding = min(padding, max(0, rows - len(lines) - 1))
    # Clear padding lines too, or leftover content from the previous frame ghosts.
    padding_text = "".join("\r\033[K\n" for _ in range(padding))
    body = "\n".join(line + "\033[K" for line in lines)
    sys.stdout.write("\033[H" + padding_text + body + "\033[J")
    sys.stdout.flush()


def interactive_loop(state: StateStore) -> int:
    service = DashboardService()
    view = HomeView(service)
    reuse_caches = False
    while True:
        # Home and read-only subpages share one alternate screen; other actions run after it.
        try:
            with alternate_screen():
                action = home_loop(state, service, view, refresh=not reuse_caches)
                while ":" in action:
                    operation, product = action.split(":", 1)
                    if operation == "benchmark":
                        from .benchmark_panel import run_benchmark_panel

                        run_benchmark_panel(product or "cube")
                        reuse_caches = True
                    elif operation == "monitor":
                        from .sandbox_panel import run_sandbox_monitor

                        run_sandbox_monitor()
                        reuse_caches = True
                    elif operation == "manage":
                        from .templates_panel import run_templates_tui

                        run_templates_tui()
                        reuse_caches = True
                    else:
                        break
                    action = home_loop(
                        state, service, view, refresh=not reuse_caches
                    )
        except KeyboardInterrupt:
            # Ctrl-C: leave the alternate screen first, then clear the restored content.
            clear_screen()
            return 130
        if ":" not in action:
            # Clear once on exit to the shell so old lines do not remain above.
            clear_screen()
            return 0
        operation, product = action.split(":", 1)
        # Install/uninstall pages use a 2-column margin so all output shares one indent.
        page_indent = 2 if operation in {"install", "uninstall"} else 0
        pad = " " * page_indent
        try:
            if operation == "doctor":
                from ..report import show_doctor

                state.reload()
                show_doctor(state)
                wait_for_enter()
                reuse_caches = True
                continue
            # Only install/uninstall need a product label; other actions pass a view argument.
            label = str(product_definition(product)["label"])
            # Install/uninstall changes state (even on failure), so re-probe when returning home.
            reuse_caches = False
            # Clear the shell prompt and home-page residue; KASandbox titles omit the brand.
            clear_screen()
            operation_label = tr("安装", "Install") if operation == "install" else tr("卸载", "Uninstall")
            heading_title = (
                operation_label if label == "KASandbox" else f"{label} / {operation_label}"
            )
            print(pad + terminal_heading(heading_title))
            drained = False
            config = None
            bundle = None
            if product == "agentenv":
                drained = input(pad + tr(
                    "确认已停投、排空 AgentENV Sandbox 且处于维护窗口？[y/N] ",
                    "Confirm AgentENV traffic is stopped, sandboxes drained and in a maintenance window? [y/N] ",
                )).strip().lower() == "y"
                if not drained:
                    continue
            if operation == "install":
                bundle = input(pad + tr(
                    f"离线包目录或 tar.gz，直接回车使用 {default_bundle(product)}：",
                    f"Bundle directory or tar.gz, press Enter for {default_bundle(product)}: ",
                )).strip() or None
                if product == "agentenv":
                    config = input(pad + tr(
                        "节点配置路径，直接回车使用包内 agentenv.toml：",
                        "Node config path, press Enter for agentenv.toml in bundle: ",
                    )).strip() or None
            if operation == "uninstall":
                command_uninstall(
                    UninstallOptions(
                        product=product,
                        yes=False,
                        stop_harbor=False,
                        purge_runtime_data=False,
                        drained=drained,
                    ),
                    show_steps=True,
                )
            elif operation == "install":
                command_install(
                    InstallOptions(
                        bundle=bundle,
                        product=product,
                        yes=False,
                        config=config,
                        drained=drained,
                    ),
                    show_steps=True,
                    choose_optional=pick_optional_components,
                )
        except (EOFError, KeyboardInterrupt):
            print("\n" + pad + tr("操作已中断。", "Operation interrupted."), file=sys.stderr)
            if not sys.stdin.isatty():
                return 130
        except (CliError, ProductUnavailableError, OSError) as exc:
            if page_indent:
                lines = str(exc).splitlines() or [""]
                rendered = (
                    f"\n{pad}✗ {lines[0]}"
                    + "".join(f"\n{pad}  {line}" for line in lines[1:])
                )
                print(paint(rendered, 196, bold=True), file=sys.stderr)
            else:
                print(paint(f"\n✗ {exc}", 196, bold=True), file=sys.stderr)
        wait_for_enter(indent=page_indent)
