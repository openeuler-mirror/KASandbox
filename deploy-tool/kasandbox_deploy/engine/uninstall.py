"""Generic uninstall flow driven by a per-product ``UninstallPlan``."""

from __future__ import annotations

import datetime as dt
import json
import os
import re
import shutil
import signal
import time
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING

from ..core.dnf import remove_packages
from ..core.env import (
    e2b_redis_port,
    now_iso,
    output,
    port_is_listening,
    read_env_file,
    rpm_query,
    tcp_listener_rows,
)
from ..core.errors import CliError
from ..core.exec import CommandRunner, run
from ..core.k8s import foreign_e2b_webhook, k8s_json, local_k8s_node
from ..translations import tr
from ..core.paths import (
    AGENTENV_RUNTIME_DIR,
    AGENTENV_UNIT,
    AGENTENV_WEBHOOK_NAME,
    CRI_MULTIPLEX_SOCKET,
    CRI_MULTIPLEX_UNIT,
    E2B_DIR,
    MUX_CNI_DROPIN,
    E2B_DNS_MARKER,
    E2B_DNSMASQ_CONF,
    E2B_EDGE_HTTP_ENTRY_CONF,
    E2B_EDGE_HTTP_ENTRY_DIR,
    E2B_EDGE_HTTP_ENTRY_PID,
    E2B_EDGE_HTTP_ENTRY_UNIT,
    E2B_ENV,
    E2B_HOST_PORTS,
    E2B_HOSTS_FILE,
    E2B_HOSTS_MARKER,
    E2B_ORCHESTRATOR_UNIT,
    E2B_REDIS_PORT,
    E2B_WEBHOOK_RELEASE,
    INGRESS_HTTP_PORT,
    backup_root,
    log_dir,
)
from .runner import Step, run_logged_step
from ..style import accent, visible_width

if TYPE_CHECKING:
    from ..core.state import StateStore

E2B_PORT_RELEASE_TIMEOUT = 60

#: Uninstall steps, kept in the same order as ``_steps()``.
UNINSTALL_STEPS: tuple[tuple[str, str], ...] = (
    ("backup", "备份当前配置"),
    ("workload", "停止并移除工作负载"),
    ("harbor", "处理 Harbor"),
    ("release", "释放系统资源"),
    ("rpms", "卸载 RPM"),
    ("cleanup", "清理残留文件"),
    ("verify", "验证卸载"),
)


@dataclass(frozen=True)
class UninstallPlan:
    """What a product's uninstall must remove and preserve."""

    label: str
    scope: frozenset[str]
    remove_rpms: tuple[str, ...]
    require_absent: tuple[str, ...] = ()
    expect_present: tuple[str, ...] = ()

    @property
    def removes_kasandbox(self) -> bool:
        return "kasandbox" in self.scope

    @property
    def removes_e2b(self) -> bool:
        return "e2b" in self.scope


class UninstallFlow:
    """Execute one uninstall plan against the deployed stack."""

    def __init__(self, request, plan: UninstallPlan) -> None:
        # keep_harbor defaults to True via UninstallRequest; never override it downward.
        self.request = request
        self.plan = plan
        self.state: StateStore = request.state
        self.keep_harbor = request.keep_harbor
        self.purge_runtime_data = request.purge_runtime_data
        self.runner = CommandRunner(log_name="uninstall", verbose=getattr(request, "verbose", False))
        self.backup_dir: Path | None = None
        self.preserved_paths: list[Path] = []
        self.foreign_webhook = ""
        self.redis_port = E2B_REDIS_PORT

    # Shared machinery

    def command(self, args, *, timeout=None, cwd=None, check=True, quiet=False):
        return self.runner.run(args, timeout=timeout, cwd=cwd, check=check, quiet=quiet)

    def _steps(self) -> list[Step]:
        functions = {
            "backup": self.backup,
            "workload": self.remove_workload,
            "harbor": self.stop_harbor,
            "release": self.release_host_resources,
            "rpms": self.remove_rpms,
            "cleanup": self.cleanup,
            "verify": self.verify,
        }
        return [
            Step(step_id, title, functions[step_id], getattr(self, f"_check_{step_id}", None))
            for step_id, title in UNINSTALL_STEPS
        ]

    # Step post-checks

    def _check_backup(self) -> bool:
        return self.backup_dir is not None and self.backup_dir.is_dir()

    def _check_workload(self) -> bool:
        if "e2b" not in self.plan.scope:
            return True
        if self.foreign_webhook:
            return not self.e2b_helm_releases()
        pods = k8s_json(["get", "pods", "-n", "e2b"]).get("items", [])
        return len(pods) == 0

    def _check_harbor(self) -> bool:
        if self.keep_harbor or self.foreign_webhook:
            return True
        return not port_is_listening(30443)

    def _check_rpms(self) -> bool:
        return all(rpm_query(name) == "missing" for name in self.plan.remove_rpms)

    def _check_cleanup(self) -> bool:
        """Return whether E2B_DIR is in the state expected for this plan."""

        if not E2B_DIR.exists():
            return True
        needs_move = self.plan.removes_kasandbox and not self.keep_harbor
        return not needs_move

    def _check_verify(self) -> bool:
        if output(["systemctl", "is-active", "e2b-orchestrator"]) == "active":
            return False
        if any(port_is_listening(port) for port in self.e2b_host_ports()):
            return False
        if local_k8s_node().get("ready") != "Ready":
            return False
        return all(path.exists() for path in self.preserved_paths)

    def execute(self) -> None:
        if self.plan.removes_e2b:
            self.redis_port = e2b_redis_port(read_env_file(E2B_ENV))
            self.foreign_webhook, _ = foreign_e2b_webhook()
            if not self.foreign_webhook:
                self.foreign_webhook, _ = foreign_e2b_webhook(AGENTENV_WEBHOOK_NAME)
            if self.foreign_webhook and (self.plan.removes_kasandbox or self.purge_runtime_data):
                raise CliError(
                    f"Webhook 由 {self.foreign_webhook} 管理，请使用仅卸载 E2B 且保留运行时数据的模式"
                )
        for name in self.plan.require_absent:
            if rpm_query(name) != "missing":
                raise CliError(f"RPM {name} 仍安装，请先卸载对应产品后再重试")

        record = self.state.uninstall()
        record.update(
            product=self.plan.label, status="running", started_at=now_iso(),
            completed_at="", backup_dir="", failed_step=None, log_path="",
        )
        self.state.save()
        for position, step in enumerate(self._steps(), 1):
            log_path = log_dir() / f"uninstall-{step.id}.log"
            try:
                run_logged_step(step, log_path, self.runner, self.request.progress, position=position)
            except (Exception, KeyboardInterrupt) as exc:
                record.update(
                    status="interrupted" if isinstance(exc, KeyboardInterrupt) else "failed",
                    failed_step=step.id,
                    log_path=str(log_path),
                    backup_dir=str(self.backup_dir or ""),
                )
                self.state.save()
                raise

        record["status"] = "complete"
        record["completed_at"] = now_iso()
        record["backup_dir"] = str(self.backup_dir or "")
        for product_id in sorted(self.plan.scope):
            product_record = self.state.product(product_id)
            product_record["status"] = "uninstalled"
            self.state.reset_product_steps(product_id)
        self.state.save()
        print(accent(f"\n  {self.plan.label} 卸载完成", bold=True))
        summary = [
            (tr("日志目录", "Log directory"), str(log_dir())),
            (tr("备份目录", "Backup directory"), str(self.backup_dir)),
        ]
        width = max(visible_width(label) for label, _ in summary)
        for label, value in summary:
            pad = " " * max(0, width - visible_width(label))
            print(f"    {label}{pad}  {value}")

    def backup(self) -> list[tuple[str, str]]:
        stamp = dt.datetime.now().strftime("%Y%m%d-%H%M%S")
        backup = backup_root() / stamp
        backup.mkdir(parents=True, exist_ok=False)
        os.chmod(backup_root(), 0o700)
        os.chmod(backup, 0o700)
        self.backup_dir = backup

        installed = []
        for name in ("KASandbox", "e2b-infra"):
            value = rpm_query(name)
            installed.append(f"{name}\t{value}")
        (backup / "installed-products.txt").write_text("\n".join(installed) + "\n", encoding="utf-8")

        files = [
            E2B_ENV,
            E2B_DIR / "e2b-orchestrator.service",
            E2B_DIR / "orchestrator-run.sh",
            E2B_DIR / "helm" / "values.yaml",
            E2B_DIR / "config-k8s-arm64.yaml",
            E2B_DIR / "config-k8s-amd64.yaml",
            Path("/etc/systemd/system/e2b-orchestrator.service"),
            Path("/root/.e2b/config.json"),
            Path("/etc/harbor/harbor.yml"),
        ]
        copied_files: list[Path] = []
        copied_dirs: list[Path] = []
        for source in files:
            if not source.is_file():
                continue
            destination = backup / "files" / source.relative_to("/")
            destination.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(source, destination)
            copied_files.append(source)

        for source in (Path("/etc/harbor"), Path("/data/secret")):
            if source.is_dir():
                destination = backup / "directories" / source.relative_to("/")
                if destination.exists():
                    continue
                destination.parent.mkdir(parents=True, exist_ok=True)
                shutil.copytree(source, destination, symlinks=True)
                copied_dirs.append(source)

        helm_manifest = self.command(
            ["helm", "get", "manifest", "e2b-api", "-n", "e2b"],
            timeout=30,
            check=False,
        )
        if helm_manifest.returncode == 0:
            (backup / "helm-e2b-api.yaml").write_text(helm_manifest.stdout, encoding="utf-8")
        k8s_state = self.command(
            ["kubectl", "get", "all,configmap,secret", "-n", "e2b", "-o", "yaml"],
            timeout=60,
            check=False,
        )
        if k8s_state.returncode == 0:
            (backup / "kubernetes-e2b.yaml").write_text(k8s_state.stdout, encoding="utf-8")

        self.preserved_paths = [
            path
            for path in (
                Path("/etc/kubernetes"),
                Path("/var/lib/etcd"),
                Path("/data/postgres"),
                Path("/data/registry"),
                Path("/data/database"),
                Path("/etc/harbor"),
            )
            if path.exists()
        ]
        (backup / "preserved-paths.txt").write_text(
            "\n".join(str(path) for path in self.preserved_paths) + "\n",
            encoding="utf-8",
        )
        record = self.state.uninstall()
        record["backup_dir"] = str(backup)
        self.state.save()
        # List each backed-up source path instead of a count.
        notes: list[tuple[str, str]] = [(tr("备份目录", "Backup directory"), str(backup))]
        notes.extend((tr("备份文件", "Backup file"), str(path)) for path in copied_files)
        notes.extend((tr("备份目录", "Backup directory"), str(path)) for path in copied_dirs)
        return notes

    def e2b_helm_releases(self) -> list[str]:
        result = self.command(
            ["helm", "list", "--all", "-n", "e2b", "--filter",
             f"^(e2b-api|{E2B_WEBHOOK_RELEASE})$", "-o", "json"],
            timeout=20,
        )
        return [release["name"] for release in json.loads(result.stdout)]

    def remove_workload(self) -> list[tuple[str, str]]:
        if not self.plan.removes_e2b:
            return [("工作负载", "KASandbox 无独立 Kubernetes 工作负载")]
        self.command(["systemctl", "disable", "--now", "e2b-orchestrator"], check=False)
        self.command(["systemctl", "reset-failed", "e2b-orchestrator"], check=False, quiet=True)
        releases = self.e2b_helm_releases()
        if E2B_WEBHOOK_RELEASE in releases:
            self.command(
                ["helm", "uninstall", E2B_WEBHOOK_RELEASE, "-n", "e2b", "--wait", "--timeout", "5m"],
                timeout=330,
            )
        if self.foreign_webhook:
            if "e2b-api" in releases:
                self.command(
                    ["helm", "uninstall", "e2b-api", "-n", "e2b", "--wait", "--timeout", "5m"],
                    timeout=330,
                )
            return [
                (tr("E2B Helm 发布", "E2B Helm releases"), tr("已移除", "removed")),
                (tr("其他 Webhook", "Other webhook"), tr(f"保留 {self.foreign_webhook}", f"kept {self.foreign_webhook}")),
            ]
        self.command(
            ["kubectl", "delete", "mutatingwebhookconfiguration", "e2b-webhook", "--ignore-not-found"],
            check=False,
        )
        helm_result = self.command(
            ["helm", "uninstall", "e2b-api", "-n", "e2b", "--wait", "--timeout", "5m"],
            timeout=330,
            check=False,
        )
        self.command(
            ["kubectl", "delete", "all", "--all", "-n", "e2b", "--ignore-not-found", "--wait=true"],
            timeout=180,
            check=False,
        )
        self.stop_stale_product_processes()
        self.command(
            ["kubectl", "delete", "pods", "-n", "e2b", "--all", "--force", "--grace-period=0"],
            timeout=60,
            check=False,
        )
        helm_note = tr("已移除", "removed") if helm_result.returncode == 0 else tr("不存在", "not present")
        notes: list[tuple[str, str]] = [
            ("Orchestrator", tr("已停止", "stopped")),
            (tr("E2B Helm 发布", "E2B Helm releases"), helm_note),
            (tr("E2B 工作负载", "E2B workloads"), tr("已移除", "removed")),
        ]
        notes.extend(self._remove_owned_ingress())
        namespace_note = self._remove_e2b_namespace()
        if namespace_note:
            notes.append(namespace_note)
        return notes

    def _remove_owned_ingress(self) -> list[tuple[str, str]]:
        """Clean up only the ingress-nginx installed by this tool; keep an existing external ingress."""

        if not self.state.product("e2b").get("owned_ingress_nginx"):
            return []
        self.command(
            [
                "kubectl", "delete", "validatingwebhookconfiguration",
                "ingress-nginx-admission", "--ignore-not-found",
            ],
            timeout=60,
            check=False,
        )
        result = self.command(
            [
                "kubectl", "delete", "namespace", "ingress-nginx",
                "--ignore-not-found", "--wait=true", "--timeout=180s",
            ],
            timeout=200,
            check=False,
        )
        if result.returncode == 0:
            self.state.product("e2b")["owned_ingress_nginx"] = False
            self.state.save()
            return [("ingress-nginx", tr("已移除，由本工具安装", "removed; installed by this tool"))]
        return [("ingress-nginx", tr("清理失败，请人工确认", "cleanup failed; manual check required"))]

    def _remove_e2b_namespace(self) -> tuple[str, str] | None:
        """Without an external shared webhook, the E2B namespace is reclaimed along with the product."""

        if self.foreign_webhook:
            return None
        probe = self.command(
            ["kubectl", "get", "namespace", "e2b", "--ignore-not-found", "-o", "name"],
            timeout=30,
            check=False,
        )
        if "e2b" not in (probe.stdout or ""):
            return None
        result = self.command(
            ["kubectl", "delete", "namespace", "e2b", "--ignore-not-found", "--wait=true", "--timeout=120s"],
            timeout=150,
            check=False,
        )
        if result.returncode == 0:
            return (tr("e2b 命名空间", "e2b namespace"), tr("已移除", "removed"))
        return (tr("e2b 命名空间", "e2b namespace"), tr("清理失败，请人工确认", "cleanup failed; manual check required"))

    def e2b_host_ports(self) -> tuple[int, ...]:
        return tuple(self.redis_port if port == E2B_REDIS_PORT else port for port in E2B_HOST_PORTS)

    def stop_stale_product_processes(self) -> None:
        listeners = output(["ss", "-ltnp"], timeout=10)
        product_names = {"api", "client-proxy", "orchestrator", "envd"}
        stopped: set[int] = set()
        for line in listeners.splitlines():
            match = re.search(
                r":(" + "|".join(str(port) for port in self.e2b_host_ports()) + r")\s",
                line,
            )
            if not match:
                continue
            for pid_text in re.findall(r"pid=(\d+)", line):
                pid = int(pid_text)
                if pid in stopped:
                    continue
                try:
                    executable = Path(f"/proc/{pid}/exe").resolve().name
                    cgroup = Path(f"/proc/{pid}/cgroup").read_text(encoding="utf-8")
                except OSError:
                    continue
                if executable not in product_names:
                    continue
                container_match = re.search(r"cri-containerd-([0-9a-f]{12,64})\.scope", cgroup)
                if container_match:
                    self.command(
                        ["crictl", "stop", container_match.group(1)],
                        timeout=60,
                        check=False,
                    )
                for sig, delay in ((signal.SIGTERM, 2), (signal.SIGKILL, 0)):
                    try:
                        os.kill(pid, sig)
                    except ProcessLookupError:
                        break
                    if delay:
                        time.sleep(delay)
                stopped.add(pid)

    def stop_harbor(self) -> list[tuple[str, str]]:
        if self.foreign_webhook:
            return [("Harbor", tr("保留运行，供共享部署继续使用", "kept running for shared deployments"))]
        compose = E2B_DIR / "harbor" / "docker-compose.yml"
        if self.keep_harbor:
            # Keep data and images; stop containers to release ports for the next install.
            if compose.is_file() and shutil.which("docker-compose"):
                result = self.command(
                    ["docker-compose", "-f", str(compose), "stop"],
                    timeout=180,
                    check=False,
                )
                state = (
                    tr("已停止，数据保留", "stopped, data kept")
                    if result.returncode == 0
                    else tr("停止失败，数据保留", "stop failed, data kept")
                )
            else:
                state = tr("未找到 compose，数据保留", "compose not found, data kept")
            return [("Harbor", state), (tr("持久化数据", "Persistent data"), tr("/data 保留", "/data kept"))]
        if compose.is_file() and shutil.which("docker-compose"):
            result = self.command(
                ["docker-compose", "-f", str(compose), "down", "--remove-orphans"],
                timeout=180,
                check=False,
            )
            state = tr("已停止", "stopped") if result.returncode == 0 else tr("已跳过", "skipped")
        else:
            state = tr("未找到 compose", "compose not found")
        return [("Harbor", state), (tr("持久化数据", "Persistent data"), tr("/data 保留", "/data kept"))]

    def release_host_resources(self) -> list[tuple[str, str]]:
        """Release host resources registered during install: port 80, DNS, hosts, unit."""

        notes: list[tuple[str, str]] = []
        self.released_ports: list[int] = getattr(self, "released_ports", [])

        # Port 80: local nginx entry fallback.
        if E2B_EDGE_HTTP_ENTRY_PID.is_file():
            nginx = shutil.which("nginx")
            if nginx:
                self.command(
                    [
                        nginx, "-p", str(E2B_EDGE_HTTP_ENTRY_DIR),
                        "-c", str(E2B_EDGE_HTTP_ENTRY_CONF), "-s", "stop",
                    ],
                    timeout=20,
                    check=False,
                )
            E2B_EDGE_HTTP_ENTRY_PID.unlink(missing_ok=True)
            self.released_ports.append(INGRESS_HTTP_PORT)
            notes.append((tr("入口 nginx", "nginx entry"), tr(f"{INGRESS_HTTP_PORT} 已释放", f"{INGRESS_HTTP_PORT} released")))

        # Port 80: socat entry unit fallback, including orphaned processes.
        edge_unit = E2B_EDGE_HTTP_ENTRY_UNIT
        edge_active = output(["systemctl", "is-active", "e2b-edge-http-entry"], timeout=10) == "active"
        if edge_unit.is_file() or edge_active:
            if edge_unit.is_file():
                self.command(
                    ["systemctl", "disable", "--now", "e2b-edge-http-entry"],
                    timeout=30,
                    check=False,
                )
                edge_unit.unlink(missing_ok=True)
                self.command(["systemctl", "daemon-reload"], timeout=30, check=False)
            else:
                self.command(
                    ["systemctl", "stop", "e2b-edge-http-entry"],
                    timeout=30,
                    check=False,
                )
                if output(["systemctl", "is-active", "e2b-edge-http-entry"], timeout=10) == "active":
                    pid = output(
                        ["systemctl", "show", "-p", "MainPID", "--value", "e2b-edge-http-entry"],
                        timeout=10,
                    )
                    if pid.isdigit() and int(pid) > 0:
                        self.command(["kill", pid], timeout=10, check=False)
                self.command(
                    ["systemctl", "reset-failed", "e2b-edge-http-entry"],
                    timeout=20,
                    check=False,
                    quiet=True,
                )
            if INGRESS_HTTP_PORT not in self.released_ports:
                self.released_ports.append(INGRESS_HTTP_PORT)
            notes.append((tr("入口 socat", "socat entry"), tr(f"{INGRESS_HTTP_PORT} 已释放", f"{INGRESS_HTTP_PORT} released")))

        # Preserve host DNS rules and services shared with other workloads.
        resolver = E2B_DNSMASQ_CONF.with_name("resolv.conf")
        for path in (resolver, E2B_DNSMASQ_CONF):
            if not path.is_file() or path.is_symlink():
                continue
            text = path.read_text(encoding="utf-8")
            kept = "".join(line for line in text.splitlines(keepends=True) if E2B_DNS_MARKER not in line)
            if kept == text:
                continue
            path.write_text(kept, encoding="utf-8")
            notes.append((path.name, tr("已移除 E2B 解析配置", "removed E2B resolver config")))
            if path == E2B_DNSMASQ_CONF and output(["systemctl", "is-active", "dnsmasq"]) == "active":
                self.command(["systemctl", "restart", "dnsmasq"])

        # Remove resolver entries added to /etc/hosts during install.
        hosts = E2B_HOSTS_FILE
        if hosts.is_file():
            original = hosts.read_text(encoding="utf-8")
            kept = [line for line in original.splitlines() if E2B_HOSTS_MARKER not in line]
            if len(kept) != len(original.splitlines()):
                hosts.write_text("\n".join(kept) + "\n", encoding="utf-8")
                notes.append((tr("hosts 解析", "hosts entry"), tr("已移除 test.e2b.app", "removed test.e2b.app")))

        # systemd unit registered at runtime (not owned by the RPM).
        if E2B_ORCHESTRATOR_UNIT.is_file():
            # Stop before deleting; otherwise the process keeps running and verify fails.
            self.command(["systemctl", "stop", "e2b-orchestrator"], check=False)
            self.command(["systemctl", "disable", "e2b-orchestrator"], check=False)
            E2B_ORCHESTRATOR_UNIT.unlink()
            self.command(["systemctl", "reset-failed", "e2b-orchestrator"], check=False)
            self.command(["systemctl", "daemon-reload"], check=False)
            notes.append((tr("systemd 单元", "systemd unit"), tr("已停止并移除 e2b-orchestrator", "stopped and removed e2b-orchestrator")))

        notes.extend(self.release_leftover_units())

        if not notes:
            notes.append((tr("系统资源", "Host resources"), tr("无需释放", "nothing to release")))
        return notes

    def release_leftover_units(self) -> list[tuple[str, str]]:
        """Stop and remove install-time units and leftover sockets, preserving shared ones."""

        notes: list[tuple[str, str]] = []
        units: list[tuple[str, Path]] = []

        consumers = self.cri_consumers()
        # If kubelet still points at the mux, switch it back to containerd before removing RPMs.
        others = [reason for reason in consumers if reason != "kubelet 已接入该 CRI"]
        # If the mux is unusable, revert kubelet even if another product is registered.
        mux_unusable = not CRI_MULTIPLEX_UNIT.is_file() or not (
            E2B_DIR / "bin" / "cri-multiplex"
        ).is_file()
        if "kubelet 已接入该 CRI" in consumers and (not others or mux_unusable):
            reverted = self.revert_kubelet_endpoint()
            if reverted:
                notes.append(reverted)
            consumers = []
        if CRI_MULTIPLEX_UNIT.is_file():
            if consumers:
                notes.append(
                    ("cri-multiplex", tr("保留：", "kept: ") + "、".join(consumers))
                )
            else:
                units.append(("cri-multiplex", CRI_MULTIPLEX_UNIT))
        # Keep aenv.service while native AgentENV files remain.
        native_gone = not self.native_agentenv_installed()
        if AGENTENV_UNIT.is_file() and rpm_query("agentenv") == "missing" and native_gone:
            units.append(("aenv", AGENTENV_UNIT))

        for name, unit in units:
            self.command(["systemctl", "stop", name], check=False)
            self.command(["systemctl", "disable", name], check=False)
            unit.unlink(missing_ok=True)
            dropin = unit.with_name(unit.name + ".d")
            if dropin.is_dir():
                shutil.rmtree(dropin, ignore_errors=True)
            self.command(["systemctl", "reset-failed", name], check=False)
            notes.append((tr("systemd 单元", "systemd unit"), tr(f"已停止并移除 {name}", f"stopped and removed {name}")))
        if units:
            self.command(["systemctl", "daemon-reload"], check=False)

        # Remove the E2B CNI drop-in so the shared mux does not keep E2B's config.
        cni_dropin = MUX_CNI_DROPIN
        if cni_dropin.is_file():
            cni_dropin.unlink(missing_ok=True)
            notes.append((tr("E2B CNI 配置", "E2B CNI drop-in"), tr(f"已移除 {cni_dropin}", f"removed {cni_dropin}")))
            self.command(["systemctl", "daemon-reload"], check=False)

        # Do not delete runtime sockets while the service is alive; the process keeps the old inode.
        aenv_alive = output(["systemctl", "is-active", "aenv"]).strip() == "active"
        mux_result = self.command(["systemctl", "is-active", "cri-multiplex"], check=False)
        mux_alive = getattr(mux_result, "stdout", "").strip() == "active"
        for path, label in (
            (CRI_MULTIPLEX_SOCKET, "cri-multiplex.sock"),
            (AGENTENV_RUNTIME_DIR, "aenv/"),
        ):
            if path == CRI_MULTIPLEX_SOCKET and mux_alive:
                notes.append(("/run/cri-multiplex.sock", tr("保留：cri-multiplex 仍在运行", "kept: cri-multiplex is still running")))
                continue
            if path == AGENTENV_RUNTIME_DIR and aenv_alive:
                notes.append(("/run/aenv", tr("保留：aenv 仍在运行", "kept: aenv is still running")))
                continue
            if not path.exists():
                continue
            if path.is_dir():
                shutil.rmtree(path, ignore_errors=True)
            else:
                path.unlink(missing_ok=True)
            if path.exists():
                notes.append((f"/run/{label}", tr("删除失败，仍被占用", "remove failed; still in use")))
            else:
                notes.append((f"/run/{label}", tr("已删除", "removed")))
        return notes

    #: (package, label, units) pairs for components that may use the shared CRI.
    CRI_CONSUMERS = (
        ("agentenv", "AgentENV", ("aenv",)),
        ("cubesandbox", "Cube", ("cube-sandbox-cubelet", "cube-sandbox-cubemaster")),
    )

    @staticmethod
    def native_agentenv_installed() -> bool:
        """Return whether native AgentENV is still installed."""

        return any(
            path.exists()
            for path in (
                Path("/usr/local/bin/aenv"),
                Path("/usr/local/bin/server"),
                Path("/var/lib/aenv"),
            )
        )

    def cri_consumers(self) -> list[str]:
        """Return components that still depend on the shared cri-multiplex."""

        reasons: list[str] = []
        for package, label, units in self.CRI_CONSUMERS:
            if rpm_query(package) != "missing":
                reasons.append(f"{label} 已安装")
                continue
            if any(
                output(["systemctl", "is-active", unit]).strip() == "active"
                for unit in units
            ):
                reasons.append(f"{label} 运行中")

        endpoint = self._kubelet_cri_endpoint()
        if "cri-multiplex.sock" in endpoint:
            reasons.append("kubelet 已接入该 CRI")

        if self._has_live_sandboxes():
            reasons.append("仍有沙箱在运行")
        return reasons

    def _kubelet_cri_endpoint(self) -> str:
        try:
            args = Path(f"/proc/{self._kubelet_pid()}/cmdline").read_bytes().split(b"\0")
        except (OSError, ValueError):
            return ""
        # kubelet's argv uses --container-runtime-endpoint=... (double dash).
        for arg in args:
            text = arg.lstrip(b"-").decode(errors="replace")
            if text.startswith("container-runtime-endpoint="):
                return text[len("container-runtime-endpoint="):]
        return ""

    def _has_live_sandboxes(self) -> bool:
        """Return whether AgentENV or Cube still has live sandboxes."""

        if shutil.which("aenv") is not None:
            result = run(["aenv", "list", "--output", "json"], timeout=30)
            if result.returncode == 0:
                text = (result.stdout or "").strip()
                if text.startswith("[") and text not in ("[]", ""):
                    try:
                        if json.loads(text):
                            return True
                    except ValueError:
                        pass
        if shutil.which("cubeopscli") is not None:
            result = run(["cubeopscli", "sandbox", "list"], timeout=30)
            if result.returncode == 0 and (result.stdout or "").strip():
                lines = [
                    line
                    for line in (result.stdout or "").splitlines()[1:]
                    if line.strip()
                ]
                if lines:
                    return True
        return False

    @staticmethod
    def _kubelet_pid() -> int:
        pids = output(["pgrep", "-x", "kubelet"]).split()
        return int(pids[0]) if pids and pids[0].isdigit() else 0

    def revert_kubelet_endpoint(
        self, candidates: list[Path] | None = None
    ) -> tuple[str, str] | None:
        """Point kubelet back from cri-multiplex to containerd."""

        marker = "unix:///run/cri-multiplex.sock"
        target = "unix:///run/containerd/containerd.sock"
        if candidates is None:
            candidates = [
                Path("/var/lib/kubelet/kubeadm-flags.env"),
                Path("/var/lib/kubelet/config.yaml"),
                *sorted(Path("/etc/systemd/system/kubelet.service.d").glob("*.conf")),
            ]
        changed: list[str] = []
        for path in candidates:
            if not path.is_file():
                continue
            text = path.read_text(encoding="utf-8", errors="replace")
            if marker not in text:
                continue
            backup = path.with_name(path.name + ".bak-kasandbox")
            if not backup.exists():
                backup.write_text(text, encoding="utf-8")
            path.write_text(text.replace(marker, target), encoding="utf-8")
            changed.append(str(path))
        if not changed:
            return None
        self.command(["systemctl", "daemon-reload"], check=False)
        self.command(["systemctl", "restart", "kubelet"], check=False)
        ready = self.wait_node_ready()
        suffix = tr("，节点已就绪", ", node is ready") if ready else tr("，节点未在 120 秒内回到就绪", ", node did not return to ready within 120s")
        return (
            tr("kubelet 端点", "kubelet endpoint"),
            tr("已回退到 containerd，修改文件：", "switched back to containerd; changed files: ")
            + ", ".join(changed)
            + suffix,
        )

    def wait_node_ready(self, timeout: float = 120) -> bool:
        """Wait for the local node to return to Ready."""

        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            try:
                result = run(["kubectl", "get", "nodes", "--no-headers"], timeout=15)
            except OSError:
                return False          # Do not block when kubectl is unavailable.
            if result.returncode == 0:
                text = result.stdout or ""
                if text and all(" Ready " in f" {line} " for line in text.splitlines()):
                    return True
            time.sleep(5)
        return False

    def shared_files(self, package: str) -> list[tuple[Path, bytes, int]]:
        """Return files shared with other installed packages (uninstall would delete them).

        Scans all package file lists; ``rpm -q --whatprovides`` misses duplicates.
        """

        listing = output(["rpm", "-ql", package], timeout=60)
        wanted = {
            line.strip()
            for line in listing.splitlines()
            if line.strip() and Path(line.strip()).is_file()
        }
        if not wanted:
            return []
        kept = {name for name in self.plan.remove_rpms}
        owners: dict[str, set[str]] = {path: set() for path in wanted}
        # Output: package name on its own line, then its file paths, one per line.
        table = output(
            ["rpm", "-qa", "--qf", "%{NAME}\n[%{FILENAMES}\n]"], timeout=180
        )
        current = ""
        for line in table.splitlines():
            if not line:
                continue
            if line.startswith("/"):
                if line in owners and current:
                    owners[line].add(current)
            else:
                current = line.strip()
        shared: list[tuple[Path, bytes, int]] = []
        for raw in sorted(wanted):
            others = owners.get(raw, set()) - kept - {package}
            if not others:
                continue
            path = Path(raw)
            try:
                shared.append((path, path.read_bytes(), path.stat().st_mode))
            except OSError:
                continue
        return shared

    def remove_rpms(self) -> list[tuple[str, str]]:
        packages = [name for name in self.plan.remove_rpms if rpm_query(name) != "missing"]
        preserved: list[tuple[Path, bytes, int]] = []
        for package in packages:
            preserved.extend(self.shared_files(package))
        if packages:
            remove_packages(self.runner, packages, timeout=600)
        restored = 0
        for path, payload, mode in preserved:
            try:
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(payload)
                path.chmod(mode & 0o7777)
                restored += 1
            except OSError:
                continue
        remaining = [name for name in self.plan.remove_rpms if rpm_query(name) != "missing"]
        if remaining:
            raise CliError(f"RPM 卸载后仍存在: {', '.join(remaining)}")
        notes = [(tr("已卸载", "Removed"), ", ".join(packages) if packages else tr("无 RPM", "no RPM"))]
        if restored:
            notes.append((
                tr("共享文件", "Shared files"),
                tr(f"已恢复 {restored} 个，其它包仍在使用", f"restored {restored}; still used by other packages"),
            ))
        return notes

    def _remove_runtime_dir(self, path: Path) -> None:
        """Delete the runtime directory, unmounting it first if needed."""

        if path.is_mount():
            result = self.command(["umount", str(path)], timeout=60, check=False)
            if result.returncode != 0 or path.is_mount():
                detail = (result.stdout or result.stderr or "").strip()
                raise CliError(
                    f"无法卸载运行时目录 {path}: {detail[-200:] or '仍处于挂载状态'}"
                )
        shutil.rmtree(path)

    def cleanup(self) -> list[tuple[str, str]]:
        notes: list[tuple[str, str]] = []
        if E2B_DIR.exists():
            if self.plan.removes_e2b and not self.plan.removes_kasandbox:
                notes.append((tr("KASandbox 文件", "KASandbox files"), tr(f"{E2B_DIR} 保留", f"{E2B_DIR} kept")))
            elif not self.keep_harbor and self.backup_dir:
                destination = self.backup_dir / "runtime-tree"
                shutil.move(str(E2B_DIR), destination)
                notes.append((tr("残留运行目录", "Runtime directory"), tr(f"移至 {destination}", f"moved to {destination}")))
            else:
                notes.append((tr("残留运行目录", "Runtime directory"), tr(f"{E2B_DIR} 保留", f"{E2B_DIR} kept")))
        if self.purge_runtime_data:
            for path in (Path("/fc-vm"), Path("/fc-envd"), Path("/mnt/snapshot-cache")):
                if path.is_dir():
                    self._remove_runtime_dir(path)
                    notes.append((tr("运行时数据", "Runtime data"), tr(f"已删除 {path}", f"deleted {path}")))
        else:
            notes.append((tr("运行时数据", "Runtime data"), tr("/fc-vm /fc-envd /mnt/snapshot-cache 保留", "/fc-vm /fc-envd /mnt/snapshot-cache kept")))
        self.command(["systemctl", "daemon-reload"], check=False)
        return notes

    def verify_e2b_port_release(self, ports: tuple[int, ...]) -> None:
        timeout = E2B_PORT_RELEASE_TIMEOUT if self.plan.removes_e2b else 0
        deadline = time.monotonic() + timeout
        waiting = False
        while occupied := [port for port in ports if port_is_listening(port)]:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                details = []
                for port in occupied:
                    try:
                        rows = tcp_listener_rows(port, "127.0.0.1")
                    except CliError as exc:
                        rows = [str(exc)]
                    details.extend(rows)
                ports_text = ", ".join(map(str, occupied))
                detail = "；".join(details) or "未获取到 TCP 监听进程"
                raise CliError(
                    tr(
                        f"卸载后端口 {ports_text} 仍在监听，等待上限 {timeout} 秒。{detail}",
                        f"ports {ports_text} still listening after uninstall; waited up to {timeout}s. {detail}",
                    )
                )
            if not waiting:
                print("  等待 E2B 端口释放")
                waiting = True
            time.sleep(min(2, remaining))

    def verify(self) -> list[tuple[str, str]]:
        expected_absent = self.plan.remove_rpms
        remaining = [name for name in expected_absent if rpm_query(name) != "missing"]
        if remaining:
            raise CliError(f"仍安装: {', '.join(remaining)}")
        for name in self.plan.expect_present:
            if rpm_query(name) == "missing":
                raise CliError(f"卸载 {self.plan.label} 时不应移除 {name}")
        if output(["systemctl", "is-active", "e2b-orchestrator"]) == "active":
            raise CliError("e2b-orchestrator 仍在运行")
        self.verify_e2b_port_release(self.e2b_host_ports())
        for port in getattr(self, "released_ports", []):
            if port_is_listening(port, "127.0.0.1") or port_is_listening(port):
                raise CliError(f"卸载后端口 {port} 仍被占用")
        if self.plan.removes_e2b and self.e2b_helm_releases():
            raise CliError("E2B Helm release 仍存在")
        pod_count = 0
        deadline = time.monotonic() + 30
        while not self.foreign_webhook and time.monotonic() < deadline:
            pod_count = len(k8s_json(["get", "pods", "-n", "e2b"]).get("items", []))
            if pod_count == 0:
                break
            time.sleep(1)
        if pod_count:
            raise CliError(f"e2b 命名空间仍有 {pod_count} 个 Pod")
        node = local_k8s_node()
        if node.get("ready") != "Ready":
            # Wait out the NotReady window after kubelet restarts before failing.
            self.wait_node_ready(timeout=60)
            node = local_k8s_node()
        if node.get("ready") != "Ready":
            raise CliError("Kubernetes 节点未保持 Ready")
        missing = [str(path) for path in self.preserved_paths if not path.exists()]
        if missing:
            raise CliError(f"持久化路径被意外删除: {', '.join(missing)}")
        notes = [
            (tr("产品 RPM", "Product RPM"), tr("已全部卸载", "all removed")),
            (tr("产品服务/端口", "Product services/ports"), tr("已停止", "stopped")),
        ]
        if self.plan.removes_e2b:
            notes.append(
                (tr("Helm/工作负载", "Helm/workloads"), tr("已移除", "removed"))
            )
        notes.extend(
            [
                ("Kubernetes", f"{node['name']} 已就绪"),
                (
                    tr("持久化数据", "Persistent data"),
                    tr(
                        f"{len(self.preserved_paths)} 项保留",
                        f"{len(self.preserved_paths)} kept",
                    ),
                ),
            ]
        )
        return notes
