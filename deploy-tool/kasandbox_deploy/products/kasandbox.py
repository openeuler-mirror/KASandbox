"""KASandbox product installer."""

from __future__ import annotations

import os

from ..core.bundle import repo_rpms
from ..core.env import output, read_env_file, rpm_query
from ..core.errors import CliError
from ..core.exec import run
from ..core.paths import E2B_DIR, E2B_ENV
from ..core.webhook_image import (
    WEBHOOK_IMAGE_TAG,
    ensure_webhook_chart_tag,
    node_webhook_refs,
    webhook_image_tag,
)
from ..engine.uninstall import UninstallFlow, UninstallPlan
from ..style import warning
from .base import (
    InstallRequest,
    InstallRunBase,
    ProductSpec,
    UninstallRequest,
    finish_install,
    run_steps,
)
from .e2b_harbor import HarborDeployer

# Step table for the TASK confirmation page; the display layer adds step numbers.
# Preflight runs silently before the task starts and aborts on failure.
#
#   deps   → install system dependencies
#   bundle → verify offline bundle
#   backup → back up old installation (for manual rollback)
#   rpms   → install RPMs (must precede e2b-infra)
#   env    → configure .env from the current node
#   verify → verify installation
# The doc's cluster-creation step is not required for KASandbox-only installs.
INSTALL_STEPS: tuple[tuple[str, str], ...] = (
    ("deps", "安装系统依赖"),
    ("bundle", "校验 KASandbox 离线包"),
    ("backup", "备份旧安装"),
    ("rpms", "安装 KASandbox RPM"),
    ("env_migrate", "迁移旧 .env 配置"),
    ("env", "配置 .env"),
    # Write .env first for SERVER_IP, then install and start Harbor for E2B to reuse.
    ("harbor_install", "安装 Harbor"),
    ("harbor_start", "启动 Harbor"),
    ("verify", "验证安装"),
    ("webhook_tag", "为 Webhook 镜像补齐 chart 标签"),
)

# Optional dependencies from the KASandbox repo; dnf fails if a minimal bundle lacks them.
KASANDBOX_DEPENDENCY_RPMS = ("mooncake", "spdiag", "umdk-urma-lib")

# Remove packages that would block KASandbox replacement; umdk-urma-lib is not removed.
KASANDBOX_REMOVE_RPMS = ("KASandbox", "mooncake", "spdiag")


class KasandboxInstallRun(InstallRunBase):
    INSTALL_STEPS = INSTALL_STEPS

    def step_functions(self) -> dict:
        return {
            "deps": self.install_system_dependencies,
            "bundle": self.verify_bundle,
            "backup": self.backup,
            "rpms": self.install_rpms,
            "env_migrate": self.migrate_env,
            "harbor_install": self.install_harbor,
            "harbor_start": self.start_harbor,
            "env": self.configure_env,
            "verify": self.verify_install,
            "webhook_tag": self.tag_webhook_image,
        }

    def _harbor(self) -> HarborDeployer:
        """The Harbor installer lives in the e2b offline bundle."""

        return HarborDeployer(
            self.runner, self.bundle.parent / "e2b", env_path=E2B_ENV
        )

    def install_harbor(self) -> list[tuple[str, str]]:
        """Install Harbor in the KASandbox stage so E2B can reuse it."""

        return self._harbor().install_harbor_from_bundle()

    def start_harbor(self) -> list[tuple[str, str]]:
        return self._harbor().start_harbor()

    def tag_webhook_image(self) -> list[tuple[str, str]]:
        """Add the AgentENV chart's tag to the e2b-webhook image (skip dangling ``<none>`` images)."""

        target = webhook_image_tag(self.bundle) or WEBHOOK_IMAGE_TAG
        return [("Webhook 镜像", ensure_webhook_chart_tag(target=target))]

    def step_checks(self) -> dict:
        """Per-step success checks for the panel's green ✓."""

        def bundle_ok() -> bool:
            return (self.bundle / "SHA256SUMS").is_file() and bool(
                repo_rpms(self.repo, "KASandbox")
            )

        def rpms_ok() -> bool:
            return rpm_query("KASandbox") != "missing"

        def verify_ok() -> bool:
            binary = E2B_DIR / "bin" / "cri-multiplex"
            return binary.is_file() and os.access(binary, os.X_OK)

        def env_ok() -> bool:
            values = read_env_file(E2B_ENV)
            return bool((values.get("SERVER_IP") or "").strip()) and bool(
                (values.get("DEPLOY_MODE") or "").strip()
            )

        def env_migrate_ok() -> bool:
            return True

        def harbor_ok() -> bool:
            return self._harbor().reachable()

        def webhook_tag_ok() -> bool:
            target = webhook_image_tag(self.bundle) or WEBHOOK_IMAGE_TAG
            tags, digests = node_webhook_refs()
            # No webhook image on disk: the step is skipped, so treat it as passed.
            return target in tags or not (tags + digests)

        return {
            "deps": self.deps_ok,
            "bundle": bundle_ok,
            "backup": self.backup_ok,
            "rpms": rpms_ok,
            "env_migrate": env_migrate_ok,
            "harbor_install": harbor_ok,
            "harbor_start": harbor_ok,
            "env": env_ok,
            "verify": verify_ok,
            "webhook_tag": webhook_tag_ok,
        }

    def install_rpms(self) -> list[tuple[str, str]]:
        """Install KASandbox from the offline repo; ``dnf remove`` deletes the RPM-owned ``.env``.

        Before anything is removed the install transaction is replayed with
        ``--setopt=tsflags=test`` so a missing/conflicting package aborts while
        the old installation is still usable.  The old ``.env`` is restored
        separately by the ``env_migrate`` step after the operator chooses.
        """

        e2b_current = rpm_query("e2b-infra")
        reinstall_with_e2b = "e2b" in self.scope
        if not reinstall_with_e2b and e2b_current != "missing":
            # Refuse a KASandbox-only reinstall while e2b-infra remains: both RPMs share /opt/e2b-infra/bin.
            raise CliError("E2B Runtime 已安装；请先卸载 E2B，再重新安装 KASandbox")
        current = rpm_query("KASandbox")
        remove_packages: list[str] = []
        if current != "missing":
            required_by = output(["rpm", "-q", "--whatrequires", "KASandbox"])
            if required_by and "no package" not in required_by:
                raise CliError(f"其他 RPM 依赖旧 KASandbox，不能自动卸载: {required_by}")
            print(warning(f"卸载旧包：{current}"))
            remove_packages.append("KASandbox")
        if reinstall_with_e2b and e2b_current != "missing":
            # Remove old e2b-infra first: both RPMs own files under /opt/e2b-infra/bin.
            print(warning(f"重装前移除旧 E2B Runtime：{e2b_current}"))
            remove_packages.append("e2b-infra")
        install_args = [
            "install",
            "--allowerasing",
            "KASandbox",
            *KASANDBOX_DEPENDENCY_RPMS,
        ]
        if remove_packages:
            # Validate the install transaction before the destructive remove:
            # if the package set cannot be installed, the node keeps its files.
            self.dnf_local([*install_args, "--setopt=tsflags=test"])
        if remove_packages:
            self.runner.run(
                [
                    "dnf",
                    "-y",
                    "remove",
                    "--setopt=clean_requirements_on_remove=False",
                    *remove_packages,
                ]
            )

        # One transaction for package and dependencies; --allowerasing drops conflicting old side packages.
        self.dnf_local(install_args)
        installed = rpm_query("KASandbox")
        if installed == "missing":
            raise CliError("KASandbox RPM 安装后未找到")
        return [("已安装", installed)]

    def verify_install(self) -> list[tuple[str, str]]:
        """Verify KASandbox files, cri-multiplex executability and RPM integrity (ignoring .env)."""
        required = [
            E2B_DIR / "bin" / "cri-multiplex",
            E2B_DIR / "bin" / "e2b-webhook",
            E2B_DIR / "helm" / "Chart.yaml",
            E2B_DIR / "build.sh",
            E2B_DIR / "k8s-deploy.sh",
        ]
        for path in required:
            if not path.exists():
                raise CliError(f"缺少安装文件: {path}")
        # .env is maintained by S6, so rpm -V always flags it; ignore it during verification.
        verification = run(["rpm", "-V", "KASandbox"], timeout=60)
        unexpected = [
            line
            for line in verification.stdout.splitlines()
            if line.strip() and not line.rstrip().endswith(str(E2B_ENV))
        ]
        if verification.returncode != 0 and unexpected:
            raise CliError("RPM 校验发现异常: " + "; ".join(unexpected[:5]))
        try:
            result = run([str(E2B_DIR / "bin" / "cri-multiplex"), "--help"], timeout=5)
            if result.returncode != 0:
                raise CliError(f"cri-multiplex 返回 {result.returncode}")
        except (OSError, CliError) as exc:
            raise CliError(f"cri-multiplex 无法执行: {exc}") from exc
        if (E2B_DIR / "bin" / "api").exists():
            # bin/api belongs to e2b-infra; its presence means an old leftover. Warn only.
            print(warning("检测到旧 e2b-infra 残留的 api 文件"))
        notes = [
            ("cri-multiplex", "可执行"),
            ("e2b-webhook", "已存在"),
            (
                "RPM 校验",
                "通过，.env 由本工具维护"
                if verification.returncode != 0
                else "通过",
            ),
        ]
        # check-env.sh assumes Nomad mode; record its output for reference only.
        check_env = E2B_DIR / "check-env.sh"
        if check_env.is_file():
            result = run(["bash", str(check_env)], timeout=120)
            failures = [line for line in result.stdout.splitlines() if "检查未通过" in line]
            if failures:
                count = failures[0].split("共")[-1].split("项")[0].strip()
                notes.append(("check-env", f"{count} 项未通过，Nomad 检查仅供参考"))
            elif "全部检查通过" in result.stdout:
                notes.append(("check-env", "通过"))
            else:
                notes.append(("check-env", f"退出码 {result.returncode}，仅供参考"))
        return notes


class KasandboxProduct:
    spec = ProductSpec(
        id="kasandbox",
        label="KASandbox",
        package="KASandbox",
        description="KASandbox control-plane runtime and deployment files.",
    )
    scope = frozenset({"kasandbox"})

    def is_installed(self) -> bool:
        return rpm_query(self.spec.package) != "missing"

    def optional_components(self):
        """No optional components."""

        return ()

    def install_steps(self) -> list[tuple[str, str]]:
        return list(INSTALL_STEPS)

    def install(self, request: InstallRequest) -> None:
        # Check before the state machine so a rejected reinstall does not mark the healthy record failed.
        if "e2b" not in self.scope:
            e2b_current = rpm_query("e2b-infra")
            if e2b_current != "missing":
                raise CliError("E2B Runtime 已安装；请先卸载 E2B，再重新安装 KASandbox")
        run_obj = KasandboxInstallRun(request, scope=self.scope)
        run_steps(
            request,
            ("kasandbox",),
            run_obj.steps(),
            command_runner=run_obj.runner,
        )
        finish_install(self.spec.label, indent=2)

    def uninstall_targets(self) -> tuple[str, ...]:
        """RPMs removed on uninstall (shown on the confirmation page)."""

        return KASANDBOX_REMOVE_RPMS

    def uninstall(self, request: UninstallRequest) -> None:
        UninstallFlow(
            request,
            UninstallPlan(
                label=self.spec.label,
                scope=self.scope,
                remove_rpms=KASANDBOX_REMOVE_RPMS,
                require_absent=("e2b-infra",),
            ),
        ).execute()
