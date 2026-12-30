"""CLI argument parsing and command dispatch."""

from __future__ import annotations

import argparse
import os
import signal
import sys
from typing import Callable

from . import VERSION
from .actions import command_install, command_manage_templates, command_uninstall
from .core.bundle import resolve_bundle
from .core.errors import CliError
from .core.paths import AGENTENV_DEFAULT_CONFIG
from .core.state import StateStore
from .options import InstallOptions, UninstallOptions
from .products import PRODUCT_DEFS, ProductUnavailableError, install_product_defs, product_ids
from .report import plan, show_doctor, show_status
from .style import paint, terminal_heading
from .translations import tr

#: Commands that only read state and may therefore die on a closed stdout pipe
#: (``./kasandbox status | head``) without leaving a half-done operation behind.
#: Install/uninstall must keep running even if ``tee`` exits.
_READ_ONLY_COMMANDS = frozenset(
    {"status", "plan", "doctor", "version", "help", "ports", "check-bundle"}
)


def _configure_sigpipe(command: str) -> None:
    if command in _READ_ONLY_COMMANDS and hasattr(signal, "SIGPIPE"):
        signal.signal(signal.SIGPIPE, signal.SIG_DFL)


def _cmd_home(_args: argparse.Namespace) -> int:
    state = StateStore()
    if sys.stdin.isatty() and sys.stdout.isatty() and os.environ.get("TERM") != "dumb":
        from .ui import interactive_loop

        return interactive_loop(state)
    from .ui import render_home

    render_home(state)
    return 0


def _cmd_install(args: argparse.Namespace) -> int:
    return command_install(
        InstallOptions(
            bundle=args.bundle,
            product=args.product,
            yes=args.yes,
            strict_disk=args.strict_disk,
            resume_from=args.resume_from,
            verbose=args.verbose,
            config=args.config,
            drained=args.drained,
            env_migration=args.env_migration,
            optional=tuple(
                part.strip()
                for item in args.optional
                for part in item.split(",")
                if part.strip()
            ),
        )
    )


def _cmd_uninstall(args: argparse.Namespace) -> int:
    return command_uninstall(
        UninstallOptions(
            product=args.product,
            yes=args.yes,
            harbor=args.harbor,
            purge_runtime_data=args.purge_runtime_data,
            verbose=args.verbose,
            drained=args.drained,
        )
    )


def _cmd_templates(_args: argparse.Namespace) -> int:
    if sys.stdin.isatty() and sys.stdout.isatty():
        from .ui.templates_panel import run_templates_tui

        run_templates_tui()
        return 0
    return command_manage_templates()


def _cmd_status(_args: argparse.Namespace) -> int:
    show_status(StateStore())
    return 0


def _cmd_doctor(_args: argparse.Namespace) -> int:
    show_doctor(StateStore())
    return 0


def _cmd_plan(args: argparse.Namespace) -> int:
    plan(resolve_bundle(args.bundle, product=args.product), args.product)
    return 0


def _cmd_ports(_args: argparse.Namespace) -> int:
    from .core.ports import conflicts, format_table

    print(format_table())
    clashes = conflicts()
    if clashes:
        print()
        for first, second in clashes:
            print(
                f"冲突: {first.component}.{first.name} 与 "
                f"{second.component}.{second.name} 都占用 {first.port}"
            )
        return 1
    return 0


def _cmd_version(_args: argparse.Namespace) -> int:
    print(f"KASandbox CLI {VERSION}")
    return 0


def _cmd_help(_args: argparse.Namespace) -> int:
    usage()
    return 0


def _cmd_check_bundle(args: argparse.Namespace) -> int:
    # Keep this import special: check-bundle is also reachable without going
    # through the install/uninstall imports.
    from .actions import check_packages

    return check_packages(args.bundle, args.product)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(add_help=False)
    sub = parser.add_subparsers(dest="command")
    install = sub.add_parser("install", add_help=True)
    install.add_argument("--bundle", help="离线包目录或 tar.gz，默认 /home/kasandbox-package/<产品>")
    install.add_argument("--config", help=f"AgentENV 节点部署 TOML（默认 {AGENTENV_DEFAULT_CONFIG}）")
    install.add_argument("--drained", action="store_true", help="确认 AgentENV 已停投和排空，且处于维护窗口")
    install.add_argument(
        "--env-migration",
        choices=("ask", "migrate", "new"),
        default="ask",
        help="已有 .env 配置处理：ask=交互询问（--yes 时默认 migrate），migrate=迁移用户修改项，new=使用新版默认 .env",
    )
    install.add_argument("--yes", "-y", action="store_true", help="跳过交互确认")
    install.add_argument("--strict-disk", action="store_true")
    # Valid steps depend on --product; see command_install / StepRunner.
    install.add_argument("--resume-from", metavar="STEP", help="从指定步骤恢复，步骤 ID 可用 status 查看")
    install.add_argument("--verbose", action="store_true", help="显示执行命令和输出摘要")
    install.add_argument(
        "--optional",
        action="append",
        default=[],
        metavar="ID[,ID]",
        help="安装可选组件（可重复）: ingress_nginx, cri_multiplex, e2b_webhook",
    )
    install.add_argument(
        "--product",
        choices=product_ids(),
        default="kasandbox",
    )
    install.set_defaults(func=_cmd_install)

    uninstall = sub.add_parser("uninstall", add_help=True)
    uninstall.add_argument("--yes", "-y", action="store_true")
    uninstall.add_argument("--drained", action="store_true", help="确认 AgentENV 已停投和排空，且处于维护窗口")
    uninstall.add_argument(
        "--harbor",
        choices=("stop", "remove", "keep"),
        default="stop",
        help=(
            "Harbor 容器处理方式: stop=停止容器并保留数据（默认）；"
            "remove=移除容器并保留数据；keep=保持 Harbor 运行"
        ),
    )
    uninstall.add_argument(
        "--stop-harbor",
        dest="harbor",
        action="store_const",
        const="remove",
        help=argparse.SUPPRESS,
    )
    # Old boolean spelling: despite its name it actually stopped containers.
    # Keep accepting it as an alias for the default ``stop`` mode.
    uninstall.add_argument(
        "--keep-harbor",
        dest="harbor",
        action="store_const",
        const="stop",
        help=argparse.SUPPRESS,
    )
    uninstall.add_argument("--purge-runtime-data", action="store_true")
    uninstall.add_argument("--verbose", action="store_true", help="显示执行命令和输出摘要")
    uninstall.add_argument(
        "--product",
        choices=product_ids(),
        default="kasandbox",
    )
    uninstall.set_defaults(func=_cmd_uninstall)

    handlers: dict[str, Callable[[argparse.Namespace], int]] = {
        "status": _cmd_status,
        "doctor": _cmd_doctor,
        "home": _cmd_home,
        "version": _cmd_version,
        "help": _cmd_help,
        "templates": _cmd_templates,
        "ports": _cmd_ports,
    }
    for name, handler in handlers.items():
        sub.add_parser(name).set_defaults(func=handler)

    check = sub.add_parser("check-bundle")
    check.add_argument("--bundle", required=True, help="离线包仓库根目录或产品目录")
    check.add_argument("--product", choices=("kasandbox", "e2b", "cube", "agentenv", "all"), default="all")
    check.set_defaults(func=_cmd_check_bundle)

    plan_parser = sub.add_parser("plan")
    plan_parser.add_argument("--bundle")
    plan_parser.add_argument(
        "--product", choices=[str(product["id"]) for product in install_product_defs()],
        default="kasandbox",
    )
    plan_parser.set_defaults(func=_cmd_plan)
    return parser


def usage() -> None:
    print(terminal_heading("离线部署与运维"))
    print()
    print("Usage:")
    print("  ./kasandbox                     Show the interactive home page")
    print("  ./kasandbox install [opts]      Install a selected product")
    print("  ./kasandbox uninstall [opts]    Remove a selected product")
    print("  ./kasandbox templates           Manage Harbor / Cube / E2B / AgentENV templates")
    print("  ./kasandbox status              Show installation status")
    print("  ./kasandbox doctor              Run environment diagnostics")
    print("  ./kasandbox check-bundle --bundle DIR [--product NAME]")
    print("  ./kasandbox plan [--bundle PATH] Show the selected or default bundle")
    print("  ./kasandbox ports               Show the port preset table")
    print("  ./kasandbox version")
    print("  --no-color                      Disable colored output")
    print()
    print("Install options:")
    print("  --bundle PATH       (default: /home/kasandbox-package/<product>)")
    print(f"  --config PATH       (AgentENV default: {AGENTENV_DEFAULT_CONFIG})")
    print("  --drained           (AgentENV maintenance)")
    print("  --yes, -y")
    print("  --strict-disk")
    print("  --env-migration={ask,migrate,new}")
    print("  --resume-from STEP   (valid steps depend on --product)")
    print("  --verbose")
    print(f"  --product {{{','.join(product_ids())}}}")
    print()
    print("Uninstall options:")
    print("  --yes, -y")
    print("  --drained           (AgentENV maintenance)")
    print("  --harbor={stop,remove,keep}")
    print("      stop    停止 Harbor 容器，保留数据（默认）")
    print("      remove  移除 Harbor 容器，保留数据")
    print("      keep    保持 Harbor 运行，不改动容器")
    print("  --purge-runtime-data")
    print("  --verbose")
    print(f"  --product {{{','.join(product_ids())}}}")
    print()
    print("Reserved products:")
    for definition in PRODUCT_DEFS:
        if not definition.get("implemented", True):
            print(f"  {definition['id']:<9} interface reserved")


def main(argv: list[str] | None = None) -> int:
    argv = list(sys.argv[1:] if argv is None else argv)
    if "--no-color" in argv:
        from . import style

        style.COLOR = False
        argv.remove("--no-color")
    if argv and argv[0] in ("-h", "--help"):
        _configure_sigpipe("help")
        usage()
        return 0
    if argv and argv[0].startswith("-"):
        # Never treat a leading option as an implicit `install` (e.g.
        # ``./kasandbox --yes`` used to skip the confirmation accidentally).
        print(
            paint(
                tr(
                    f"✗ 未知参数: {argv[0]}；请先指定子命令（如 install、status、uninstall）",
                    f"✗ Unknown argument: {argv[0]}; specify a command first (e.g. install, status, uninstall)",
                ),
                196,
                bold=True,
            ),
            file=sys.stderr,
        )
        usage()
        return 2
    parser = build_parser()
    args = parser.parse_args(argv)
    command = args.command or "home"
    # Only read-only commands get SIGPIPE=SIG_DFL.  For install/uninstall a
    # broken pipe (``| tee`` exiting) must not kill the deployment mid-way.
    _configure_sigpipe(command)
    handler = getattr(args, "func", None) or _cmd_home
    try:
        return handler(args)
    except (CliError, ProductUnavailableError, OSError) as exc:
        print(paint(f"✗ {exc}", 196, bold=True), file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("\n已取消。", file=sys.stderr)
        return 130


if __name__ == "__main__":
    raise SystemExit(main())
