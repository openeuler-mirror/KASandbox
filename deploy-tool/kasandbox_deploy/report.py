"""Status, doctor and plan reporting (pure presentation)."""

from __future__ import annotations

import os
import shutil
from pathlib import Path

from .core.env import os_release, output, platform_machine, rpm_query
from .core.paths import E2B_DIR, log_dir
from .core.state import StateStore
from .translations import step_title, tr
from .products import PRODUCT_INSTALLERS, resolve_installer
from .style import (
    environment_marker,
    kv_line,
    package_color,
    package_display,
    section_rule,
    status_marker,
    terminal_heading,
)


def _implemented_products():
    # "Template / Harbor" is a manage panel, not an installable product; hide it from status.
    return [
        (product_id, installer)
        for product_id, installer in PRODUCT_INSTALLERS.items()
        if installer.spec.implemented and installer.spec.panel != "manage"
    ]


def show_status(state: StateStore) -> None:
    print()
    print(terminal_heading(tr("状态", "STATUS")))
    print(section_rule(tr("当前", "CURRENT"), 80))
    for _product_id, installer in _implemented_products():
        version = rpm_query(installer.spec.package)
        print(
            "  "
            + kv_line(
                installer.spec.label,
                package_display(installer.spec.label, version),
                package_color(version),
                bold=version != "missing",
            )
        )
    print(
        "  "
        + kv_line(
            "cri-multiplex",
            tr("存在", "present") if (E2B_DIR / "bin" / "cri-multiplex").exists() else tr("缺失", "missing"),
        )
    )
    print(
        "  "
        + kv_line(
            "e2b-webhook",
            tr("存在", "present") if (E2B_DIR / "bin" / "e2b-webhook").exists() else tr("缺失", "missing"),
        )
    )
    print(
        "  "
        + kv_line("Orchestrator", output(["systemctl", "is-active", "e2b-orchestrator"]) or "inactive")
    )
    uninstall = state.uninstall()
    uninstall_text = (
        f"{uninstall.get('product') or '-'} / {uninstall.get('status', 'not-run')}"
    )
    print("  " + kv_line(tr("卸载记录", "Uninstall"), uninstall_text))
    for label, key in ((tr("失败步骤", "Failed step"), "failed_step"), (tr("步骤日志", "Step log"), "log_path")):
        if uninstall.get(key):
            print("      " + kv_line(label, str(uninstall[key])))

    print()
    print(section_rule(tr("步骤", "STEPS"), 80))
    for product_id, installer in _implemented_products():
        record = state.product(product_id)
        print("  " + kv_line(installer.spec.label, str(record.get("status", "not-started")), 231, bold=True))
        for position, (step_id, title) in enumerate(installer.install_steps(), 1):
            marker = status_marker(state.step_status(product_id, step_id))
            print(f"    {marker} {position:02d}  {step_title(title)}")

    print()
    print(section_rule(tr("最近安装", "LATEST INSTALL"), 80))
    for product_id, installer in _implemented_products():
        record = state.product(product_id)
        print("  " + kv_line(installer.spec.label, str(record.get("status", "not-started"))))
        for label, key in (
            (tr("离线包", "Bundle"), "bundle"),
            (tr("备份", "Backup"), "backup_dir"),
            (tr("开始时间", "Started"), "started_at"),
            (tr("完成时间", "Completed"), "completed_at"),
            (tr("失败步骤", "Failed step"), "failed_step"),
            (tr("步骤日志", "Step log"), "log_path"),
        ):
            value = record.get(key)
            if value:
                print("      " + kv_line(label, str(value)))


def show_doctor(state: StateStore) -> None:
    """Read-only checks for the common host and product-specific paths."""
    print("\n" + terminal_heading(tr("诊断", "DOCTOR")))
    os_name = os_release().get("ID", "unknown")
    arch = platform_machine()
    print("  " + kv_line(tr("系统", "System"), f"{os_name} / {arch}"))
    free = shutil.disk_usage("/").free / 1024**3
    print("  " + kv_line(tr("根分区可用", "Root disk free"), f"{free:.1f} GiB"))
    for label, names in (
        (tr("系统工具", "System tools"), ("rpm", "dnf", "tar", "sha256sum", "curl", "systemctl")),
        ("Kubernetes", ("kubectl", "helm", "crictl", "ctr")),
        ("Cube / Harbor", ("docker", "findmnt")),
        ("AgentENV", ("jq", "modprobe", "ip", "ss")),
    ):
        missing = [name for name in names if shutil.which(name) is None]
        result = tr("缺少 ", "Missing ") + " · ".join(missing) if missing else tr("命令齐备", "All present")
        print(f"  {environment_marker(not missing)} " + kv_line(label, result))
    for label, path in (("KVM", "/dev/kvm"), (tr("ublk 已加载", "ublk loaded"), "/dev/ublk-control")):
        exists = Path(path).exists()
        print(f"  {environment_marker(exists)} " + kv_line(
            label, path if exists else tr(f"{path} 不存在", f"{path} not found")
        ))
    fs = output(["findmnt", "-no", "FSTYPE", "-T", "/data/cubelet"], timeout=5)
    print("  " + kv_line("Cube data", f"/data/cubelet · {fs or tr('未检测到文件系统', 'filesystem not detected')}"))
    print("  " + kv_line(tr("有效 UID", "Effective UID"), str(os.geteuid())))
    for product_id, installer in _implemented_products():
        status = state.run_status(product_id)
        if status in {"failed", "interrupted", "rollback-required"}:
            record = state.product(product_id)
            print("  " + kv_line(installer.spec.label, f"{status} · {record.get('failed_step') or '-'}"))
            if log := record.get("log_path"):
                print("      " + kv_line(tr("步骤日志", "Step log"), str(log)))
    print("  " + kv_line(tr("日志目录", "Logs"), str(log_dir())))


def plan(bundle: Path, product: str) -> None:
    installer = resolve_installer(product)
    print(section_rule(tr(f"安装 / {installer.spec.label}", f"Install / {installer.spec.label}"), 80))
    print("  " + kv_line(tr("离线包", "Bundle"), str(bundle)))
    for position, (step_id, title) in enumerate(installer.install_steps(), 1):
        print(f"  S{position}  {step_title(title)}  [{step_id}]")
