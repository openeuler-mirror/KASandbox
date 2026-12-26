"""CLI argument parsing and command dispatch."""

from __future__ import annotations

import argparse
import os
import signal
import sys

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


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(add_help=False)
    sub = parser.add_subparsers(dest="command")
    install = sub.add_parser("install", add_help=True)
    install.add_argument("--bundle", help="离线包目录或 tar.gz，默认 /home/kasandbox-package/<产品>")
    install.add_argument("--config", help=f"AgentENV 节点部署 TOML（默认 {AGENTENV_DEFAULT_CONFIG}）")
    install.add_argument("--drained", action="store_true", help="确认 AgentENV 已停投和排空，且处于维护窗口")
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

    uninstall = sub.add_parser("uninstall", add_help=True)
    uninstall.add_argument("--yes", "-y", action="store_true")
    uninstall.add_argument("--drained", action="store_true", help="确认 AgentENV 已停投和排空，且处于维护窗口")
    uninstall.add_argument("--stop-harbor", action="store_true")
    uninstall.add_argument("--keep-harbor", dest="stop_harbor", action="store_false")
    uninstall.set_defaults(stop_harbor=False)
    uninstall.add_argument("--purge-runtime-data", action="store_true")
    uninstall.add_argument("--verbose", action="store_true", help="显示执行命令和输出摘要")
    uninstall.add_argument(
        "--product",
        choices=product_ids(),
        default="kasandbox",
    )

    for name in ("status", "doctor", "home", "version", "help", "templates", "ports"):
        sub.add_parser(name)
    check = sub.add_parser("check-bundle")
    check.add_argument("--bundle", required=True, help="离线包仓库根目录或产品目录")
    check.add_argument("--product", choices=("kasandbox", "e2b", "cube", "agentenv", "all"), default="all")
    plan_parser = sub.add_parser("plan")
    plan_parser.add_argument("--bundle")
    plan_parser.add_argument(
        "--product", choices=[str(product["id"]) for product in install_product_defs()],
        default="kasandbox",
    )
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
    print("  --resume-from STEP   (valid steps depend on --product)")
    print("  --verbose")
    print(f"  --product {{{','.join(product_ids())}}}")
    print()
    print("Uninstall options:")
    print("  --yes, -y")
    print("  --drained           (AgentENV maintenance)")
    print("  --stop-harbor")
    print("  --purge-runtime-data")
    print("  --verbose")
    print(f"  --product {{{','.join(product_ids())}}}")
    print()
    print("Reserved products:")
    for definition in PRODUCT_DEFS:
        if not definition.get("implemented", True):
            print(f"  {definition['id']:<9} interface reserved")


def main(argv: list[str] | None = None) -> int:
    if hasattr(signal, "SIGPIPE"):
        signal.signal(signal.SIGPIPE, signal.SIG_DFL)
    argv = list(sys.argv[1:] if argv is None else argv)
    if "--no-color" in argv:
        from . import style

        style.COLOR = False
        argv.remove("--no-color")
    if argv and argv[0] in ("-h", "--help"):
        usage()
        return 0
    if argv and argv[0].startswith("-") and argv[0] not in ("-h", "--help"):
        argv.insert(0, "install")
    parser = build_parser()
    args = parser.parse_args(argv)
    command = args.command or "home"
    try:
        if command == "check-bundle":
            from .actions import check_packages

            return check_packages(args.bundle, args.product)
        if command == "home":
            state = StateStore()
            if sys.stdin.isatty() and sys.stdout.isatty() and os.environ.get("TERM") != "dumb":
                from .ui import interactive_loop

                return interactive_loop(state)
            from .ui import render_home

            render_home(state)
            return 0
        if command == "ports":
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
        if command == "install":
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
                    optional=tuple(
                        part.strip()
                        for item in args.optional
                        for part in item.split(",")
                        if part.strip()
                    ),
                )
            )
        if command == "uninstall":
            return command_uninstall(
                UninstallOptions(
                    product=args.product,
                    yes=args.yes,
                    stop_harbor=args.stop_harbor,
                    purge_runtime_data=args.purge_runtime_data,
                    verbose=args.verbose,
                    drained=args.drained,
                )
            )
        if command == "templates":
            if sys.stdin.isatty() and sys.stdout.isatty():
                from .ui.templates_panel import run_templates_tui

                run_templates_tui()
                return 0
            return command_manage_templates()
        if command == "status":
            show_status(StateStore())
            return 0
        if command == "doctor":
            show_doctor(StateStore())
            return 0
        if command == "plan":
            state = StateStore()
            plan(resolve_bundle(args.bundle, state, product=args.product), args.product)
            return 0
        if command == "version":
            print(f"KASandbox CLI {VERSION}")
            return 0
        usage()
        return 0
    except (CliError, ProductUnavailableError, OSError) as exc:
        print(paint(f"✗ {exc}", 196, bold=True), file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("\n已取消。", file=sys.stderr)
        return 130


if __name__ == "__main__":
    raise SystemExit(main())
