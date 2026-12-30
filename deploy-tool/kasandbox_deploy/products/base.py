"""Product extension contracts and shared install-run machinery."""

from __future__ import annotations

import datetime as dt
import os
import re
import shutil
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Callable, Protocol, Sequence, runtime_checkable

from ..core.bundle import repo_rpms
from ..core.env import (
    directory_size_mb,
    os_release,
    output,
    platform_machine,
    rpm_query,
    rpm_query_from_file,
    update_env_file,
)
from ..core.errors import CliError
from ..core.exec import CommandRunner, run
from ..core.fs import atomic_write
from ..core.k8s import local_k8s_node
from ..core.paths import E2B_DIR, E2B_ENV, E2B_IMAGE_ARCHIVE, backup_root, log_dir
from ..translations import tr
from ..engine.progress import StepProgress
from ..engine.runner import Step, StepOutputTee, StepRunner
from ..style import accent, kv_line, section_rule, warning

if TYPE_CHECKING:
    from ..core.state import StateStore


class ProductUnavailableError(RuntimeError):
    """Raised when a product is registered but its installer is not implemented."""


@dataclass(frozen=True)
class ProductSpec:
    """Stable metadata used by the CLI, dashboard and product registry."""

    id: str
    label: str
    package: str
    description: str
    implemented: bool = True
    unavailable_reason: str = ""
    #: ``install`` = install/uninstall product; ``manage`` = tool panel (e.g. templates).
    panel: str = "install"
    primary_action: str = "INSTALL"

    def as_dict(self) -> dict[str, str | bool]:
        return {
            "id": self.id,
            "label": self.label,
            "package": self.package,
            "description": self.description,
            "implemented": self.implemented,
            "panel": self.panel,
            "primary_action": self.primary_action,
        }


@dataclass(frozen=True)
class OptionalComponent:
    """Optional subcomponent selected via a checkbox in the install flow."""

    id: str
    label: str
    description: str
    default: bool = False
    description_en: str = ""


@dataclass(frozen=True)
class MonitorPackage:
    """RPM tracked on the dashboard that is not an installable product."""

    rpm: str
    label: str


MONITOR_PACKAGES: tuple[MonitorPackage, ...] = (
    MonitorPackage(rpm="mooncake", label="Mooncake"),
    MonitorPackage(rpm="spdiag", label="SpDiag"),
    MonitorPackage(rpm="umdk-urma-lib", label="UMDK"),
    MonitorPackage(rpm="libummu", label="libummu"),
)


@dataclass(frozen=True)
class InstallRequest:
    """Inputs required by a product installer."""

    bundle: Path
    state: StateStore
    verbose: bool = False
    strict_disk: bool = False
    resume_from: str | None = None
    #: Selected optional component ids (empty means install none).
    optional: tuple[str, ...] = ()
    # Presentation sink for the live step panel; ``None`` keeps plain CLI output.
    progress: StepProgress | None = None
    config: Path | None = None
    drained: bool = False
    #: Old .env policy: ``ask`` (prompt in a TTY), ``migrate`` or ``new``.
    env_migration: str = "ask"


@dataclass(frozen=True)
class UninstallRequest:
    """Inputs required by a product uninstaller; ``keep_harbor=True`` keeps Kubernetes, Harbor and data."""

    state: StateStore
    keep_harbor: bool = True
    purge_runtime_data: bool = False
    #: Same as install: panel-style output for uninstall steps.
    progress: StepProgress | None = None
    drained: bool = False
    verbose: bool = False
    #: Harbor action selected by ``--harbor={stop,remove,keep}``.  ``None`` keeps
    #: the legacy ``keep_harbor`` behaviour for callers built before this field.
    harbor: str | None = None


@runtime_checkable
class ProductInstaller(Protocol):
    """Interface every installable KASandbox component must implement."""

    spec: ProductSpec
    scope: frozenset[str]

    def optional_components(self) -> tuple[OptionalComponent, ...]:
        """Return the subcomponents this product can optionally install."""

    def is_installed(self) -> bool:
        """Return whether the component is currently installed."""

    def install_steps(self) -> list[tuple[str, str]]:
        """Return (step_id, title) pairs for this product's install flow."""

    def install(self, request: InstallRequest) -> None:
        """Install the component."""

    def uninstall(self, request: UninstallRequest) -> None:
        """Uninstall the component without removing Kubernetes or persistent data."""


class ReservedProduct:
    """Registry entry whose implementation is intentionally deferred."""

    scope: frozenset[str]
    spec: ProductSpec

    def optional_components(self) -> tuple[OptionalComponent, ...]:
        return ()

    def is_installed(self) -> bool:
        return rpm_query(self.spec.package) != "missing"

    def install_steps(self) -> list[tuple[str, str]]:
        return []

    def install(self, request: InstallRequest) -> None:
        raise ProductUnavailableError(self.spec.unavailable_reason)

    def uninstall(self, request: UninstallRequest) -> None:
        raise ProductUnavailableError(self.spec.unavailable_reason)


def _should_warn_old_e2b_runtime(product_id: str) -> bool:
    """Whether /opt/e2b-infra is an old runtime dir worth warning about (E2B/KASandbox only)."""

    if product_id in {"cube", "agentenv"}:
        return False
    if product_id == "e2b":
        return rpm_query("e2b-infra") != "missing"
    return True


def preflight_checks(
    product_id: str,
    bundle: Path,
    *,
    strict_disk: bool,
    compact: bool = False,
    quiet: bool = False,
    indent: int = 0,
) -> None:
    """Run environment preflight checks for system, Kubernetes and disk prerequisites."""

    if not compact and not quiet:
        print(f"\n{section_rule('PREFLIGHT', 80)}")
    os_data = os_release()
    os_id = os_data.get("ID", "").lower()
    if platform_machine() != "aarch64":
        raise CliError("当前离线包只支持 aarch64")
    if os_id != "openeuler":
        raise CliError(f"当前只支持 openEuler，检测到 ID={os_data.get('ID', 'unknown')}")
    # Only check commands invoked directly by later steps.
    commands = ["rpm", "sha256sum", "tar", "curl", "systemctl"]
    if product_id == "cube":
        commands.extend(["docker", "findmnt"])
    else:
        commands.extend(["dnf", "kubectl", "helm", "crictl"])
    missing_commands = [command for command in commands if not shutil.which(command)]
    if missing_commands:
        raise CliError("缺少命令: " + "、".join(missing_commands) + "。请先运行 doctor 检查节点环境")
    # e2b-infra requires KASandbox's scripts and config.
    if product_id == "e2b" and rpm_query("KASandbox") == "missing":
        raise CliError("安装 E2B 前需要先安装 KASandbox")
    # All nodes must be Ready.
    node = None if product_id == "cube" else local_k8s_node()
    if node is not None and node.get("ready") != "Ready":
        raise CliError(f"Kubernetes 节点 {node.get('name')} 当前不是 Ready")

    def say(text: str) -> None:
        if not quiet:
            print(" " * indent + text)

    # Require at least twice the offline bundle size in free disk.
    free_mb = shutil.disk_usage("/").free // (1024 * 1024)
    bundle_mb = directory_size_mb(bundle)
    if free_mb < bundle_mb * 2:
        message = f"根分区可用 {free_mb // 1024}GiB，低于离线包大小两倍"
        if strict_disk:
            raise CliError(message)
        say(warning(f"{message}；继续安装"))

    # Warn only for a real E2B runtime dir, not during sequential installs.
    if E2B_DIR.exists() and _should_warn_old_e2b_runtime(product_id):
        say(warning("检测到已有 /opt/e2b-infra 运行目录；本次安装会覆盖或复用现有内容"))
    backend = f"k8s {node['name']}/Ready" if node is not None else "Cube 本机"
    # Interactive installs skip the summary lines; warnings remain.
    if compact:
        return
    for label, value in (
        ("系统", os_data.get("PRETTY_NAME", "openEuler")),
        ("架构", platform_machine()),
        ("离线包", f"{bundle_mb} MiB"),
        ("根分区可用", f"{free_mb // 1024} GiB"),
        ("Kubernetes", f"{node['name']} / {node.get('address', '-')} / Ready") if node is not None else ("模式", backend),
    ):
        say("  " + kv_line(label, value))
    say(accent("  完成"))


def _cpio_member(data: bytes, target: str) -> bytes | None:
    """Return one file from a newc-format cpio archive, or None."""

    target = target.lstrip("./")
    offset = 0
    while offset + 110 <= len(data):
        magic = data[offset:offset + 6]
        if magic not in (b"070701", b"070702"):
            return None
        try:
            fields = [
                int(data[offset + 6 + i * 8:offset + 6 + (i + 1) * 8], 16)
                for i in range(13)
            ]
        except ValueError:
            return None
        filesize = fields[6]
        namesize = fields[11]
        name_start = offset + 110
        name_bytes = data[name_start:name_start + namesize].rstrip(b"\0")
        name = name_bytes.decode("utf-8", errors="replace")
        data_start = (name_start + namesize + 3) & ~3
        end = data_start + filesize
        if end > len(data):
            return None
        if name.lstrip("./") == target:
            return data[data_start:end]
        if name == "TRAILER!!!":
            return None
        offset = (end + 3) & ~3
    return None


class InstallRunBase:
    """Shared state and generic steps for product install runs."""

    #: Step table for this run; subclasses set it to their product's table.
    INSTALL_STEPS: tuple[tuple[str, str], ...] = ()

    def __init__(
        self,
        request: InstallRequest,
        *,
        scope: frozenset[str],
        runner: CommandRunner | None = None,
    ) -> None:
        self.request = request
        self.bundle = request.bundle
        self.repo = request.bundle / "repo"
        self.state = request.state
        self.scope = frozenset(scope)
        self.runner = runner or CommandRunner(verbose=request.verbose)
        self.backup_dir: Path | None = None

    # -- generic steps -----------------------------------------------------------

    def verify_bundle(self) -> list[tuple[str, str]]:
        """Verify offline bundle checksums and prepare the local dnf repo."""
        requires_kasandbox = "kasandbox" in self.scope
        requires_e2b = "e2b" in self.scope
        checksum_output = self.runner.text(["sha256sum", "-c", "SHA256SUMS"], cwd=self.bundle)
        checked = len([line for line in checksum_output.splitlines() if line.strip()])
        kasandbox_rpms = repo_rpms(self.repo, "KASandbox") if requires_kasandbox else []
        if requires_kasandbox and not kasandbox_rpms:
            raise CliError("离线仓库缺少 KASandbox RPM")
        e2b_rpms = repo_rpms(self.repo, "e2b-infra") if requires_e2b else []
        if requires_e2b and not e2b_rpms:
            raise CliError(
                "离线仓库缺少 e2b-infra RPM；请把 e2b-infra-*.aarch64.rpm "
                f"放入 {self.repo} 后更新 repodata"
            )
        if requires_kasandbox:
            repomd = self.repo / "repodata" / "repomd.xml"
            if not repomd.is_file():
                if not shutil.which("createrepo_c"):
                    raise CliError("缺少 createrepo_c，无法更新离线仓库元数据")
                self.runner.text(["createrepo_c", "--quiet", "--update", str(self.repo)])
        image_archive = self.bundle / E2B_IMAGE_ARCHIVE
        image_note = image_archive.name if image_archive.is_file() else "使用节点已有镜像"
        notes = [("SHA256 校验", f"{checked} 项通过")]
        if requires_e2b:
            notes.append(("E2B RPM", e2b_rpms[-1].name.removesuffix(".rpm")))
            notes.append(("离线镜像", image_note))
        return notes

    def backup(self) -> list[tuple[str, str]]:
        """Back up current configuration before upgrading.

        The backup is used both for manual rollback and by
        :meth:`restore_backed_up_env` after a reinstall.  When this run did not
        capture any configuration file (for example the retry of a failed
        reinstall, where the RPMs are already gone) an earlier recorded
        ``backup_dir`` is kept instead of being overwritten with an empty one.
        """
        current = rpm_query("KASandbox")
        stamp = dt.datetime.now().strftime("%Y%m%d-%H%M%S")
        backup = backup_root() / stamp
        backup.mkdir(parents=True, exist_ok=True)
        os.chmod(backup_root(), 0o700)
        os.chmod(backup, 0o700)
        (backup / "installed-kasandbox.txt").write_text(current + "\n", encoding="utf-8")
        rpm_list = self.runner.run(
            ["sh", "-c", "rpm -qa --qf '%{NAME}\\t%{VERSION}-%{RELEASE}.%{ARCH}\\n' | sort"],
            timeout=15,
            echo=False,
        ).stdout.strip()
        (backup / "all-rpms.txt").write_text(rpm_list + "\n", encoding="utf-8")

        copied: list[Path] = []
        if current != "missing":
            required_by = output(["rpm", "-q", "--whatrequires", "KASandbox"])
            (backup / "required-by.txt").write_text(required_by + "\n", encoding="utf-8")
            files = [
                Path("/opt/e2b-infra/.env"),
                Path("/opt/e2b-infra/build.sh"),
                Path("/opt/e2b-infra/deploy.sh"),
                Path("/opt/e2b-infra/orchestrator-run.sh"),
                Path("/opt/e2b-infra/helm/values.yaml"),
                Path("/opt/e2b-infra/config-k8s-arm64.yaml"),
                Path("/etc/systemd/system/e2b-orchestrator.service"),
            ]
            for source in files:
                if source.exists():
                    destination = backup / "files" / source.relative_to("/")
                    destination.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copy2(source, destination)
                    copied.append(destination)
            rpm_file = self._find_old_kasandbox_rpm(current)
            if rpm_file is not None:
                shutil.copy2(rpm_file, backup / rpm_file.name)
                copied.append(backup / rpm_file.name)
                old_default_env = self._extract_rpm_env(rpm_file)
                if old_default_env is not None:
                    (backup / "rpm-default.env").write_text(
                        old_default_env, encoding="utf-8"
                    )
                    copied.append(backup / "rpm-default.env")
        previous = ""
        for product_id in self.scope:
            candidate = str(self.state.product(product_id).get("backup_dir") or "")
            if candidate and Path(candidate).is_dir():
                previous = candidate
                break
        if copied:
            self.backup_dir = backup
            for product_id in self.scope:
                self.state.product(product_id)["backup_dir"] = str(backup)
            self.state.save()
        elif previous:
            # Keep the backup that actually holds the configuration files.
            self.backup_dir = Path(previous)
        else:
            self.backup_dir = backup
        return [("备份目录", str(self.backup_dir)), ("备份版本", current)]

    # -- restoring configuration after reinstall ------------------------------

    def _backup_file(self, path: Path) -> Path | None:
        """Return the copy of *path* captured by :meth:`backup`, if any."""

        if self.backup_dir is None:
            return None
        candidate = self.backup_dir / "files" / str(path).lstrip("/")
        return candidate if candidate.is_file() else None

    def _backup_default_env(self) -> Path | None:
        """Return the old RPM's bundled ``.env`` saved by :meth:`backup`."""

        if self.backup_dir is None:
            return None
        candidate = self.backup_dir / "rpm-default.env"
        return candidate if candidate.is_file() else None

    def _find_old_kasandbox_rpm(self, current: str) -> Path | None:
        """Find the KASandbox RPM matching the installed version.

        An E2B bundle only carries ``e2b-infra`` in its own ``repo/``; the
        matching KASandbox RPM normally lives in the sibling ``kasandbox``
        bundle or the previous install bundle recorded in state.
        """

        roots: list[Path] = [self.repo, self.bundle.parent / "kasandbox" / "repo"]
        previous_bundle = str(self.state.product("kasandbox").get("bundle") or "")
        if previous_bundle:
            roots.append(Path(previous_bundle) / "repo")
        previous_backup = str(self.state.product("kasandbox").get("backup_dir") or "")
        if previous_backup:
            roots.append(Path(previous_backup))
        roots.append(Path("/home/kasandbox-package/kasandbox/repo"))
        for repo in sorted(self.bundle.parent.glob("*/repo")):
            roots.append(repo)

        seen: set[Path] = set()
        for root in roots:
            try:
                root = root.resolve()
            except OSError:
                continue
            if root in seen or not root.is_dir():
                continue
            seen.add(root)
            for rpm_file in sorted(root.glob("KASandbox-*.rpm")):
                try:
                    if rpm_query_from_file(rpm_file) == current:
                        return rpm_file
                except (OSError, CliError):
                    continue
        return None

    def _extract_rpm_env(self, rpm_file: Path) -> str | None:
        """Extract ``/opt/e2b-infra/.env`` from an old KASandbox RPM."""

        rpm2cpio = shutil.which("rpm2cpio")
        if not rpm2cpio:
            return None
        try:
            result = subprocess.run(
                [rpm2cpio, str(rpm_file)],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                timeout=30,
                check=False,
            )
        except (OSError, subprocess.TimeoutExpired):
            return None
        if result.returncode != 0:
            return None
        raw = _cpio_member(result.stdout, "opt/e2b-infra/.env")
        if raw is None:
            return None
        return raw.decode("utf-8", errors="replace")

    _ENV_KEY = re.compile(r"^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$")

    @classmethod
    def _env_entries(cls, text: str) -> dict[str, tuple[str, str]]:
        """Return key -> (raw line, value) using the last assignment in *text*."""

        entries: dict[str, tuple[str, str]] = {}
        for line in text.splitlines():
            match = cls._ENV_KEY.match(line)
            if not match:
                continue
            value = match.group(2).strip()
            if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
                value = value[1:-1]
            else:
                value = re.split(r"\s+#", value, maxsplit=1)[0].strip()
            entries[match.group(1)] = (line, value)
        return entries

    @classmethod
    def _merge_env_text(
        cls, current: str, backup: str, previous_default: str
    ) -> tuple[str, list[str], list[str]]:
        """Merge only user-changed old keys that still exist in the new .env.

        Returns ``(merged_text, migrated_keys, removed_keys)``.  Old keys that
        equal the old RPM defaults are left to the new version's defaults; old
        keys removed from the new .env are reported but never appended.
        """

        old_user = cls._env_entries(backup)
        old_default = cls._env_entries(previous_default)
        new_entries = cls._env_entries(current)
        changed = {
            key: line
            for key, (line, value) in old_user.items()
            if key in new_entries and old_default.get(key, ("", None))[1] != value
        }
        removed = sorted(key for key in old_user if key not in new_entries)
        merged: list[str] = []
        for line in current.splitlines():
            match = cls._ENV_KEY.match(line)
            key = match.group(1) if match else ""
            merged.append(changed.get(key, line))
        return "\n".join(merged) + ("\n" if merged else ""), sorted(changed), removed

    def restore_backed_up_env(self) -> str | None:
        """Merge user-modified old .env keys into the newly installed .env.

        Returns the backup file used, or ``None`` when there was no old .env
        or the old RPM default .env is unavailable.
        """

        backup = self._backup_file(E2B_ENV)
        if backup is None:
            return None
        old_default = self._backup_default_env()
        if old_default is None:
            print(warning(tr(
                "未找到上次安装的默认 .env，无法区分用户修改；未迁移配置",
                "The previous default .env was not found; cannot tell user edits apart; settings were not migrated",
            )))
            return None
        try:
            current = E2B_ENV.read_text(encoding="utf-8")
        except OSError:
            current = ""
        if not current.strip():
            print(warning(tr(
                "新版 .env 不存在或为空，未迁移配置",
                "The new .env is missing or empty; settings were not migrated",
            )))
            return None
        merged, changed, removed = self._merge_env_text(
            current,
            backup.read_text(encoding="utf-8"),
            old_default.read_text(encoding="utf-8"),
        )
        if removed:
            print(warning(tr(
                "新版 .env 已移除以下旧键，未自动恢复: " + ", ".join(removed),
                "The new .env removed these old keys; they were not restored: " + ", ".join(removed),
            )))
        if not changed:
            return None
        atomic_write(E2B_ENV, merged, 0o600)
        return str(backup)

    def migrate_env(self) -> list[tuple[str, str]]:
        """Let the operator decide whether to migrate user-modified old .env keys."""

        backup = self._backup_file(E2B_ENV)
        label = tr("配置迁移", "Config migration")
        if backup is None:
            return [(label, tr("没有可迁移的配置", "Nothing to migrate"))]
        old_default = self._backup_default_env()
        if old_default is None:
            print(warning(tr(
                "未找到上次安装的默认 .env，无法区分用户修改；未迁移配置",
                "The previous default .env was not found; cannot tell user edits apart; settings were not migrated",
            )))
            return [(label, tr("未迁移：缺少上次安装的默认配置", "Not migrated: missing previous default .env"))]
        try:
            current = E2B_ENV.read_text(encoding="utf-8")
        except OSError:
            current = ""
        if not current.strip():
            print(warning(tr(
                "新版 .env 不存在或为空，未迁移配置",
                "The new .env is missing or empty; settings were not migrated",
            )))
            return [(label, tr("未迁移：新版 .env 不可用", "Not migrated: new .env unavailable"))]
        merged, changed, removed = self._merge_env_text(
            current,
            backup.read_text(encoding="utf-8"),
            old_default.read_text(encoding="utf-8"),
        )
        if removed:
            print(warning(tr(
                "新版 .env 已移除以下旧键，未自动恢复: " + ", ".join(removed),
                "The new .env removed these old keys; they were not restored: " + ", ".join(removed),
            )))
        if not changed:
            return [(label, tr("没有需要迁移的用户配置", "No user-modified settings to migrate"))]
        choice = getattr(self.request, "env_migration", "ask")
        if choice == "ask":
            if sys.stdin.isatty():
                print(tr(
                    f"检测到 {len(changed)} 项用户修改过的配置，可迁移到新版 .env。",
                    f"Found {len(changed)} user-modified settings that can be migrated to the new .env.",
                ))
                shown = ", ".join(changed[:20])
                if len(changed) > 20:
                    shown += f" ... (+{len(changed) - 20})"
                print(tr(f"可迁移键: {shown}", f"Keys to migrate: {shown}"))
                prompt = tr("是否迁移这些配置？[Y/n] ", "Migrate these settings? [Y/n] ")
                try:
                    if isinstance(sys.stdout, StepOutputTee):
                        answer = sys.stdout.prompt(prompt).strip().lower()
                    else:
                        answer = input(prompt).strip().lower()
                except EOFError:
                    answer = "n"
                choice = "migrate" if answer not in ("n", "no") else "new"
            else:
                choice = "migrate"
        if choice != "migrate":
            return [(label, tr("未迁移，使用新版默认配置", "Not migrated; using the new default .env"))]
        atomic_write(E2B_ENV, merged, 0o600)
        return [(label, tr(f"已迁移 {len(changed)} 项用户配置", f"Migrated {len(changed)} user settings"))]

    # -- success checks shared by all product installers -----------------------

    def deps_ok(self) -> bool:
        return all(shutil.which(command) is not None for command, _ in self.SYSTEM_DEPENDENCIES)

    def backup_ok(self) -> bool:
        return self.backup_dir is not None and self.backup_dir.is_dir()

    def steps(self) -> list:
        return self.build_steps(self.INSTALL_STEPS, self.step_functions(), self.step_checks())

    # -- Generic install steps -------------------------------------------------

    # System commands needed by deployment; websocat and the e2b SDK are client-side.
    SYSTEM_DEPENDENCIES: tuple[tuple[str, str], ...] = (
        ("curl", "curl"),
        ("unzip", "unzip"),
        ("jq", "jq"),
        ("tar", "tar"),
        ("rsync", "rsync"),
        ("dnsmasq", "dnsmasq"),
        ("openssl", "openssl"),
        ("socat", "socat"),
    )

    def install_system_dependencies(self) -> list[tuple[str, str]]:
        """Install missing system dependencies from the offline repo."""

        missing = [
            (command, package)
            for command, package in self.SYSTEM_DEPENDENCIES
            if shutil.which(command) is None
        ]
        pip_missing = not self._python_pip_available()
        if not missing and not pip_missing:
            return [("系统依赖", f"已就绪，{len(self.SYSTEM_DEPENDENCIES)} 项")]

        packages = [package for _, package in missing]
        if pip_missing:
            packages.append("python3-pip")
        notes: list[tuple[str, str]] = []
        try:
            self.dnf_local(["install", *packages])
            notes.append(("离线仓库安装", ", ".join(packages)))
        except CliError as exc:
            raise CliError(f"请检查 {self.repo} 的依赖 {', '.join(packages)}：{exc}") from exc

        still_missing = [
            command for command, _ in missing if shutil.which(command) is None
        ]
        if still_missing or (pip_missing and not self._python_pip_available()):
            raise CliError(
                "系统依赖安装后仍缺失: "
                + ", ".join(still_missing or ["python3-pip"])
                + "；请把这些 RPM 加入离线包 repo/ "
            )
        return notes

    @staticmethod
    def _python_pip_available() -> bool:
        result = run(["python3", "-m", "pip", "--version"], timeout=15)
        return result.returncode == 0

    def configure_env(self) -> list[tuple[str, str]]:
        """S5: set SERVER_IP and DEPLOY_MODE from the current Kubernetes node."""

        if not E2B_ENV.is_file():
            raise CliError(f"缺少 E2B 配置文件: {E2B_ENV}")
        node = local_k8s_node()
        address = (node.get("address") or "").strip()
        if not address:
            raise CliError(
                f"节点 {node.get('name')} 没有 InternalIP，无法配置 SERVER_IP；请手工编辑 {E2B_ENV}"
            )
        update_env_file(E2B_ENV, {"SERVER_IP": address, "DEPLOY_MODE": "k8s"})
        return [("SERVER_IP", address), ("DEPLOY_MODE", "k8s")]

    # -- shared helpers -----------------------------------------------------------

    def _repo_metadata_gap(self) -> list[str]:
        """RPMs listed in repo metadata but missing from disk."""

        result = self.runner.run(
            [
                "dnf",
                "--disablerepo=*",
                f"--repofrompath=kasandbox-offline,file://{self.repo}",
                "--setopt=kasandbox-offline.gpgcheck=0",
                "--quiet",
                "repoquery",
                # dnf4 has no location tag; --location prints file:// paths.
                "--location",
            ],
            check=False,
            quiet=True,
        )
        if result.returncode != 0:
            return []
        missing: list[str] = []
        for line in (result.stdout or "").splitlines():
            location = line.strip()
            if not location or location.startswith("("):
                continue
            if location.startswith("file://"):
                local = location[len("file://"):]
            elif "://" in location or location.startswith("%"):
                continue          # skip non-local sources and unexpanded tags
            else:
                local = str(self.repo / location)
            if not Path(local).is_file():
                missing.append(Path(local).name)
        return missing

    def dnf_local(self, args: Sequence[str]) -> str:
        if args and args[0] == "install":
            missing = self._repo_metadata_gap()
            if missing:
                sample = ", ".join(missing[:3])
                raise CliError(
                    f"离线包仓库元数据与 RPM 不一致：{sample}"
                    f"{' 等' if len(missing) > 3 else ''} 在 repodata 里有记录但文件缺失。"
                    f"请在 {self.repo} 执行 createrepo_c --update . 重新生成元数据后重试"
                )
        return self.runner.text(
            [
                "dnf",
                "-y",
                "--disablerepo=*",
                f"--repofrompath=kasandbox-offline,file://{self.repo}",
                "--setopt=kasandbox-offline.gpgcheck=0",
                "--setopt=install_weak_deps=False",
                *args,
            ]
        )

    def build_steps(
        self,
        table: Sequence[tuple[str, str]],
        functions: dict[str, Callable[[], list[tuple[str, str]]]],
        checks: dict[str, Callable[[], bool]] | None = None,
    ) -> list[Step]:
        checks = checks or {}
        return [
            Step(step_id, title, functions[step_id], checks.get(step_id))
            for step_id, title in table
        ]

def finish_install(label: str, *, indent: int = 0) -> None:
    """Print the completion banner after a product's steps all succeeded."""

    prefix = " " * indent
    print(accent(f"\n{prefix}{label} 安装完成", bold=True))
    print(f"{prefix}  {tr('日志目录', 'Log directory')}  {log_dir()}")


def run_steps(
    request: InstallRequest,
    owners: Sequence[str],
    steps: Sequence[Step],
    *,
    command_runner: CommandRunner,
    log_prefix: str = "",
) -> None:
    if request.resume_from:
        # Revalidate files before skipping the integrity step on resume.
        for step in steps:
            if step.id == request.resume_from:
                break
            if step.id == "bundle":
                step.fn()
    StepRunner(
        request.state,
        owners,
        verbose=request.verbose,
        command_runner=command_runner,
        progress=request.progress,
        log_prefix=log_prefix,
    ).execute(steps, resume_from=request.resume_from, meta={"bundle": str(request.bundle)})
