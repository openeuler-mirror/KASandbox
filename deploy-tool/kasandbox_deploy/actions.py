"""Shared install and uninstall entry points for the terminal and CLI."""

from __future__ import annotations

import fcntl
import sys
from contextlib import contextmanager
from pathlib import Path

from .core.bundle import check_payloads, resolve_bundle
from .core.env import output, require_root, rpm_query
from .engine.progress import ConsoleTaskPanel
from .engine.uninstall import UNINSTALL_STEPS
from .translations import step_title, tr
from .core.errors import CliError
from .core.paths import log_dir
from .core.state import StateStore
from .options import InstallOptions, UninstallOptions
from .products import InstallRequest, UninstallRequest, resolve_installer
from .products.base import preflight_checks as _preflight
from .style import paint, section_rule, terminal_width, visible_width, wrap_text


def command_manage_templates() -> int:
    """Report template / Harbor capabilities when no TTY is available."""

    from .engine import harbor_registry, template_agentenv, template_cube, template_e2b

    print(tr("模板 / Harbor 管理需要交互式终端。", "Template / Harbor management requires an interactive terminal."))
    print(tr("能力: Harbor 项目/仓库/push/删除；Cube / E2B / AgentENV 模板 list/build/delete",
             "Capabilities: Harbor project/repository/push/delete; Cube / E2B / AgentENV template list/build/delete"))
    for name, ok in (
        ("Harbor", harbor_registry.harbor_available()),
        ("Cube", template_cube.cube_available()),
        ("E2B", template_e2b.e2b_available()),
        ("AgentENV", template_agentenv.agentenv_available()),
    ):
        mark = paint(tr("就绪", "READY"), 46, bold=True) if ok else paint(tr("不可用", "UNAVAILABLE"), 244)
        print(f"  {name:<10} {mark}")
    raise CliError(tr("非 TTY，无法进入管理菜单", "Not a TTY; cannot open the management menu"))


def _plan_lines(label: str, value: str, *, label_width: int = 0, indent: int = 0) -> list[str]:
    """Format one aligned plan row; wrapped values continue under the value column."""

    pad = " " * max(0, label_width - visible_width(label))
    prefix = " " * (2 + indent) + f"{label}{pad}  "
    width = max(8, terminal_width() - visible_width(prefix))
    chunks = wrap_text(value, width) or [""]
    lines = [prefix + chunks[0]]
    continuation = " " * visible_width(prefix)
    for chunk in chunks[1:]:
        lines.append(continuation + chunk)
    return lines


def _plan_field(label: str, value: str, *, label_width: int = 0, indent: int = 0) -> None:
    for line in _plan_lines(label, value, label_width=label_width, indent=indent):
        print(line)


def _plan_label_width(fields: list[tuple[str, str]]) -> int:
    return max((visible_width(label) for label, _ in fields), default=0)


def _step_plan_lines(
    steps: list[tuple[str, str]],
    *,
    label_width: int = 0,
    indent: int = 0,
) -> list[str]:
    lines: list[str] = []
    for position, (_step_id, title) in enumerate(steps, 1):
        lines.extend(_plan_lines(f"S{position}", step_title(title), label_width=label_width, indent=indent))
    return lines


def _print_step_plan(
    steps: list[tuple[str, str]],
    *,
    label_width: int = 0,
    indent: int = 0,
) -> None:
    for line in _step_plan_lines(steps, label_width=label_width, indent=indent):
        print(line)


def _confirm(label: str, *, yes: bool, operation: str, indent: int = 0) -> bool:
    if yes:
        return True
    if not sys.stdin.isatty():
        raise CliError(tr(f"非交互{operation}请使用 --yes", f"Non-interactive {operation}: pass --yes"))
    try:
        prompt = tr(
            f"\n{' ' * indent}确认{operation} {label}？[y/N] ",
            f"\n{' ' * indent}Confirm {operation} {label}? [y/N] ",
        )
        return input(prompt).strip().lower() in {"y", "yes"}
    except EOFError:
        return False


@contextmanager
def _deployment_lock():
    """Serialize local install/uninstall operations, including across products."""
    from .core.paths import state_dir

    directory = state_dir()
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (directory / "deployment.lock").open("a", encoding="utf-8") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise CliError(tr("已有安装或卸载任务执行中，请等待该任务结束",
                              "Another install or uninstall task is running; wait for it to finish")) from exc
        yield


def _agentenv_config_path(explicit: Path | None, bundle: Path) -> Path:
    config = (explicit.expanduser() if explicit else bundle / "agentenv.toml").resolve()
    if not config.is_file():
        raise CliError(f"找不到 AgentENV 节点部署 TOML: {config}，指定的路径不存在，请用 --config 指定")
    return config


def _agentenv_example_image(image: str) -> bool:
    """Whether the image uses an RFC 2606 placeholder registry host."""

    host = image.split("/", 1)[0].split(":", 1)[0].lower()
    return host in {"example.com", "example.org", "example.net"} or host.endswith(
        (".example.com", ".example.org", ".example.net")
    )


def _agentenv_toml_with_defaults(config: Path, bundle: Path | None = None) -> Path:
    """Fill placeholder context/node/image values in the example TOML with local values."""

    import re as _re

    from .core.bundle_compat import load_bundle_compat
    from .products import agentenv as _agentenv

    compat = load_bundle_compat(bundle)
    text = config.read_text(encoding="utf-8")
    context = output(["kubectl", "config", "current-context"], timeout=10).strip()
    nodes = output(["kubectl", "get", "nodes", "-o", "name"], timeout=15).split()
    node = nodes[0].split("/", 1)[-1] if nodes else ""
    lowered = text.lower()
    if context and ("kube-context" in text or "cluster.local" in text or "kube-context" in lowered):
        text = _re.sub(r'(?m)^context\s*=\s*".*"$', f'context = "{context}"', text)
    # Short or example-registry images are unreachable; replace them with internal refs.
    image_line = _re.search(r'(?m)^image\s*=\s*"([^"]*)"\s*$', text)
    if image_line is not None:
        current = image_line.group(1)
        placeholder = not _agentenv.is_registry_image(current) or _agentenv_example_image(
            current
        )
        if placeholder:
            from .engine import template_agentenv

            replacement = ""
            if _agentenv_example_image(current):
                # Example registry image is a placeholder; prefer the bundled Harbor image.
                replacement = _agentenv.bundled_template_image(bundle)
            if not replacement:
                replacement = template_agentenv.default_pull_image()
            if not _agentenv.is_registry_image(replacement):
                raise CliError(
                    "离线包 TOML 的 image 不是带仓库地址的完整 OCI 引用"
                    f"，当前: {current}，且无法从本机 Harbor 解析出可用镜像；"
                    "请在 agentenv.toml 中填写完整引用，"
                    f"例如 <Harbor>:30443/e2b-orchestration/{compat.agentenv_template_image}"
                )
            text = _re.sub(
                r'(?m)^image\s*=\s*".*"$', f'image = "{replacement}"', text
            )
    if node and ("node-name" in text or "node1" in text):
        # Keep an existing usable node name; only replace placeholder values.
        if "node-name" in text:
            text = _re.sub(r'(?m)^node\s*=\s*".*"$', f'node = "{node}"', text)
    import tempfile

    from .core.paths import state_dir

    for target in (state_dir() / "agentenv.toml", Path(tempfile.mkdtemp()) / "agentenv.toml"):
        try:
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(text, encoding="utf-8")
            return target
        except OSError:
            continue
    return config

def command_install(
    options: InstallOptions,
    *,
    show_steps: bool = False,
    choose_optional=None,
) -> int:
    """Validate and preview a deployment before executing product steps."""
    require_root()
    installer = resolve_installer(options.product)
    if installer.spec.panel == "manage":
        raise CliError(tr("模板 / Harbor 请使用运维菜单或 ./kasandbox templates",
                          "Use the Operations menu or ./kasandbox templates for Template / Harbor"))
    if not installer.spec.implemented:
        raise CliError(tr(f"{installer.spec.unavailable_reason}，暂不能安装",
                          f"{installer.spec.unavailable_reason}; installation is not available yet"))
    label = installer.spec.label
    steps = installer.install_steps()
    valid_steps = [step_id for step_id, _ in steps]
    agentenv = options.product == "agentenv"
    if agentenv and options.resume_from is not None:
        raise CliError(tr("AgentENV 请重新运行安装以复核前置条件",
                          "For AgentENV, rerun the install to recheck preflight conditions"))
    if options.resume_from is not None and options.resume_from not in valid_steps:
        raise CliError(tr(
            f"--resume-from 步骤 {options.resume_from} 不适用于 {label}"
            f"，可用: {', '.join(valid_steps) or '无'}",
            f"--resume-from step {options.resume_from} does not apply to {label}"
            f"; available: {', '.join(valid_steps) or 'none'}",
        ))
    if agentenv and not options.drained:
        raise CliError(tr("请停止 AgentENV 投递、排空 Sandbox 并协调维护窗口，再传入 --drained",
                          "Stop AgentENV traffic, drain sandboxes and schedule a maintenance window before passing --drained"))

    components = {component.id: component for component in installer.optional_components()}
    optional = tuple(dict.fromkeys(options.optional))
    unknown = set(optional) - components.keys()
    if unknown:
        allowed = ", ".join(components) or tr("无", "none")
        raise CliError(tr(
            f"{label} 不支持可选组件 {', '.join(sorted(unknown))}，可用: {allowed}",
            f"{label} does not support optional components {', '.join(sorted(unknown))}; available: {allowed}",
        ))

    state = StateStore()
    bundle_product = options.product if options.product in ("e2b", "agentenv", "cube") else "kasandbox"
    bundle = resolve_bundle(options.bundle, state, product=bundle_product)
    check_payloads(bundle, bundle_product)
    config = None
    config_source = None
    if agentenv:
        config_source = _agentenv_config_path(Path(options.config) if options.config else None, bundle)
        # Show the config install steps will actually use, so the plan matches execution.
        config = _agentenv_toml_with_defaults(config_source, bundle)

    # Shared page margins: headers at 2 columns, fields/steps at 4, step notes at 8.
    indent = 2
    if not agentenv:
        _preflight(
            options.product, bundle, strict_disk=options.strict_disk, compact=show_steps, indent=indent
        )

    # Choose optional components before showing the plan and confirming the install.
    if show_steps and components and choose_optional is not None:
        picked = choose_optional(
            list(components.values()),
            inline=True,
            confirm=True,
            page_indent=indent,
        )
        if picked is None:
            print(" " * indent + tr("安装已取消。", "Install cancelled."))
            return 0
        optional = tuple(picked)

    plan_fields: list[tuple[str, str]] = [(tr("离线包", "Bundle"), str(bundle))]
    if config is not None:
        plan_fields.append((tr("节点配置", "Node config"), str(config)))
        if config_source is not None and config != config_source:
            plan_fields.append((tr("源配置", "Source config"), str(config_source)))
    if components:
        plan_fields.append((tr("可选组件", "Optional components"), ", ".join(components[item].label for item in optional) or tr("无", "none")))
    if options.resume_from:
        plan_fields.append((tr("恢复起点", "Resume from"), options.resume_from))
    plan_fields.append((tr("日志目录", "Log directory"), str(log_dir())))
    label_width = _plan_label_width(plan_fields)

    print("\n" + section_rule(tr(f"安装 / {label}", f"Install / {label}"), terminal_width(), indent=indent))
    for field_label, field_value in plan_fields:
        _plan_field(field_label, field_value, label_width=label_width, indent=indent)
    if show_steps or not options.yes:
        _print_step_plan(steps, label_width=label_width, indent=indent)
    if not _confirm(label, yes=options.yes, operation=tr("安装", "install"), indent=indent):
        print(" " * indent + tr("安装已取消。", "Install cancelled."))
        return 0

    with _deployment_lock():
        state.reload()
        print(section_rule(tr("执行安装", "Running install"), terminal_width(), indent=indent), flush=True)
        installer.install(
            InstallRequest(
                bundle=bundle,
                state=state,
                verbose=options.verbose,
                strict_disk=options.strict_disk,
                resume_from=options.resume_from,
                optional=optional,
                progress=ConsoleTaskPanel(steps, show_commands=options.verbose, indent=indent),
                config=config,
                drained=options.drained,
            )
        )
    return 0


def command_uninstall(options: UninstallOptions, *, show_steps: bool = False) -> int:
    """Show the configured data and service impact before asking for confirmation."""
    require_root()
    installer = resolve_installer(options.product)
    if installer.spec.panel == "manage":
        raise CliError(tr("模板 / Harbor 请使用运维菜单", "Use the Operations menu for Template / Harbor"))
    if not installer.spec.implemented:
        raise CliError(tr(f"{installer.spec.unavailable_reason}，暂不能卸载",
                          f"{installer.spec.unavailable_reason}; uninstallation is not available yet"))
    if options.product in {"agentenv", "cube"} and (options.stop_harbor or options.purge_runtime_data):
        raise CliError(tr(f"{installer.spec.label} 卸载不支持 --stop-harbor 或 --purge-runtime-data",
                          f"{installer.spec.label} uninstall does not support --stop-harbor or --purge-runtime-data"))
    if options.product == "agentenv" and not options.drained:
        raise CliError(tr("请停止 AgentENV 投递、排空 Sandbox 并协调维护窗口，再传入 --drained",
                          "Stop AgentENV traffic, drain sandboxes and schedule a maintenance window before passing --drained"))
    steps = installer.uninstall_steps() if hasattr(installer, "uninstall_steps") else list(UNINSTALL_STEPS)
    label = installer.spec.label

    plan_fields: list[tuple[str, str]] = []
    for rpm in installer.uninstall_targets():
        version = rpm_query(rpm)
        plan_fields.append((rpm, tr("未安装", "not installed") if version == "missing" else version))
    kept = tr("保留", "keep")
    plan_fields.append(("Kubernetes", kept))
    if options.product in {"agentenv", "cube"}:
        plan_fields.append(("Harbor", kept))
        plan_fields.append((tr("运行时数据", "Runtime data"), kept))
    else:
        harbor_effect = tr("移除容器，保留数据", "remove containers, keep data") if options.stop_harbor else tr("停止容器，保留数据", "stop containers, keep data")
        plan_fields.append(("Harbor", harbor_effect + tr("，共享 Webhook 使用时保留运行", "; stays running when a shared webhook is in use")))
        runtime_paths = "/fc-vm、/fc-envd、/mnt/snapshot-cache"
        plan_fields.append((tr("运行时数据", "Runtime data"), (tr("删除 ", "delete ") if options.purge_runtime_data else kept + " ") + runtime_paths))
    if options.product == "cube":
        plan_fields.append((tr("Cube 数据目录", "Cube data directory"), "/data/cubelet " + kept))
    if options.product == "agentenv":
        plan_fields.append((tr("原生 AgentENV 服务", "Native AgentENV service"), kept))
    plan_fields.append((tr("日志目录", "Log directory"), str(log_dir())))
    label_width = _plan_label_width(plan_fields)
    # The uninstall page uses the same 2/4/8-column margins as the install page.
    indent = 2
    print("\n" + section_rule(tr(f"卸载 / {label}", f"Uninstall / {label}"), terminal_width(), indent=indent))
    for field_label, field_value in plan_fields:
        _plan_field(field_label, field_value, label_width=label_width, indent=indent)
    if show_steps or not options.yes:
        _print_step_plan(steps, label_width=label_width, indent=indent)
    if not _confirm(label, yes=options.yes, operation=tr("卸载", "uninstall"), indent=indent):
        print(" " * indent + tr("卸载已取消。", "Uninstall cancelled."))
        return 0

    with _deployment_lock():
        print(
            section_rule(tr("执行卸载", "Running uninstall"), terminal_width(), indent=indent),
            flush=True,
        )
        installer.uninstall(
            UninstallRequest(
                state=StateStore(),
                keep_harbor=not options.stop_harbor,
                purge_runtime_data=options.purge_runtime_data,
                progress=ConsoleTaskPanel(steps, show_commands=options.verbose, indent=indent),
                drained=options.drained,
                verbose=options.verbose,
            )
        )
    return 0


def check_packages(directory: str, product: str) -> int:
    """Verify local artifacts without starting an install or writing installation state."""
    from .core.exec import run

    root = Path(directory).expanduser()
    if not root.is_dir():
        raise CliError(tr(f"请指定已解包的目录: {root}", f"Specify an unpacked directory: {root}"))
    products = ("kasandbox", "e2b", "cube", "agentenv") if product == "all" else (product,)
    state = StateStore()
    failed = False
    for name in products:
        try:
            bundle = resolve_bundle(root, state, product=name)
            check_payloads(bundle, name)
            if name == "agentenv":
                from .products.agentenv import verified_bundle

                verified_bundle(bundle)
            else:
                result = run(["sha256sum", "--quiet", "-c", "SHA256SUMS"], cwd=bundle)
                if result.returncode:
                    raise CliError(result.stdout.strip() or tr("SHA256 校验失败", "SHA256 verification failed"))
            print(f"{name} OK  {bundle}")
            if name == "agentenv":
                if not (bundle / "wheels/requirements.txt").is_file():
                    print(tr("  未附 wheelhouse 清单，目标机须已安装 E2B SDK", "  No wheelhouse manifest; target node must already have E2B SDK"))
                base = next((bundle / "repo").glob("KASandbox-*.aarch64.rpm"))
                print(tr(f"  内置基础包 {base.name}", f"  Bundled base package {base.name}"))
        except (CliError, OSError, UnicodeError) as exc:
            print(f"{name} FAIL  {exc}", file=sys.stderr)
            failed = True
    return int(failed)
