"""E2B Runtime product installer."""

from __future__ import annotations

import base64
import ipaddress
import json
import os
import platform
import re
import shutil
import shlex
import time
import subprocess
import tempfile
from glob import glob
from pathlib import Path

from ..core.bundle import repo_rpms
from ..core.bundle_compat import (
    DEFAULT_E2B_REDIS_VERSION,
    load_bundle_compat,
    version_at_least,
)
from ..core.env import (
    e2b_redis_port,
    local_addresses,
    output,
    port_is_listening,
    read_env_file,
    rpm_query,
    update_env_file,
    wait_for_port,
)
from ..core.errors import CliError
from ..core.exec import run
from ..core.k8s import foreign_e2b_webhook, k8s_json, local_k8s_node, registers_e2b_admission
from ..core.webhook_image import ensure_webhook_chart_tag, webhook_image_tag
from ..core.paths import (
    MUX_CNI_DROPIN,
    CUBE_MINIO_PORT,
    E2B_API_GRPC_PORT,
    E2B_API_PORT,
    E2B_DIR,
    E2B_DNS_PORT,
    E2B_DOCKER_PROXY_PORT,
    E2B_EDGE_API_PORT,
    E2B_EDGE_HEALTH_PORT,
    E2B_EDGE_HTTP_ENTRY_CONF,
    E2B_EDGE_HTTP_ENTRY_DIR,
    E2B_EDGE_HTTP_ENTRY_PID,
    E2B_EDGE_HTTP_ENTRY_UNIT,
    E2B_DNS_LINE,
    E2B_DNS_MARKER,
    E2B_DNSMASQ_CONF,
    E2B_HARBOR_COMPOSE,
    E2B_HOSTS_FILE,
    E2B_EDGE_PROXY_PORT,
    E2B_BUILD_CACHE_STORAGE,
    E2B_ENV,
    E2B_TEMPLATE_STORAGE,
    E2B_IMAGE_ARCHIVE,
    E2B_MINIO_CONSOLE_PORT,
    E2B_MINIO_PORT,
    E2B_ORCHESTRATOR_PORT,
    E2B_ORCHESTRATOR_PROXY_PORT,
    E2B_POSTGRES_PORT,
    E2B_WEBHOOK_RELEASE,
    HARBOR_HTTP_PORT,
    HARBOR_HTTPS_PORT,
    INGRESS_HTTP_PORT,
)
from ..engine.harbor_registry import sync_host_trust
from ..engine.uninstall import UninstallFlow, UninstallPlan
from .e2b_webhook import install_e2b_webhook
from ..style import warning
from .base import (
    InstallRequest,
    OptionalComponent,
    InstallRunBase,
    ProductSpec,
    UninstallRequest,
    finish_install,
    run_steps,
)

#: Optional subcomponents, all checked by default in the install UI.
#: Only items this tool can safely install and verify are listed;
#: other optional capabilities are not automated yet.
OPTIONAL_COMPONENTS: tuple[OptionalComponent, ...] = (
    OptionalComponent(
        "ingress_nginx",
        "ingress-nginx",
        "为 *.e2b.app 提供入口控制器，需在离线包预置镜像；集群已有可跳过",
        default=True,
        description_en="Ingress controller for *.e2b.app; requires preloaded images, skip if the cluster already has one",
    ),
    OptionalComponent(
        "cri_multiplex",
        "cri-multiplex",
        "让 Kubernetes 原生调度沙箱 Pod，会重启 kubelet",
        default=True,
        description_en="Let Kubernetes natively schedule sandbox Pods; restarts kubelet",
    ),
    OptionalComponent(
        "e2b_webhook",
        "e2b-webhook",
        "沙箱 Pod 准入控制器，按模板注入配置",
        default=True,
        description_en="Sandbox Pod admission controller; injects config per template",
    ),
)

#: Offline image archives for optional components (relative to the bundle root).
OPTIONAL_IMAGE_ARCHIVES: dict[str, str] = {
    "ingress_nginx": "images/ingress-nginx-images.tar",
}

# Step names carry no number; the display layer adds S1, S2, ... in order.
PRODUCT_STEPS: tuple[tuple[str, str], ...] = (
    ("e2b_rpm", "安装 E2B Runtime RPM"),
    # Write .env first so SERVER_IP can come from the Harbor cert SAN, then confirm Harbor and project.
    ("e2b_config", "配置 .env"),
    ("harbor_start", "启动 Harbor"),
    ("harbor_project", "创建 Harbor 项目"),
    ("e2b_images", "准备离线镜像"),
    ("e2b_workload", "部署 E2B 工作负载"),
    ("e2b_orchestrator", "启动 Orchestrator"),
    ("e2b_credentials", "同步 E2B SDK 凭据"),
    ("optional", "安装可选组件"),
    ("workers", "分发 Worker 节点"),
    ("domain", "配置沙箱域名"),
    ("e2b_verify", "验证 E2B"),
)

# E2B-only install: system dependencies, bundle, backup, then the E2B steps above.
INSTALL_STEPS: tuple[tuple[str, str], ...] = (
    ("deps", "安装系统依赖"),
    ("bundle", "校验 E2B 离线包"),
    ("backup", "备份旧安装"),
    *PRODUCT_STEPS,
)


_LOOPBACK_HOSTS = {"127.0.0.1", "::1", "localhost"}

#: NBD convention from KASandbox init-client.sh: 4096 devices, inotify watching disabled.
NBD_MODULES_CONF = Path("/etc/modules-load.d/nbd.conf")
NBD_MODPROBE_CONF = Path("/etc/modprobe.d/nbd.conf")
NBD_UDEV_RULE = Path("/etc/udev/rules.d/97-nbd-device.rules")
NBD_MAX_DEVICES = 4096
#: Firecracker runtime dirs needed for template builds (created by init-client.sh).
FC_ENVD_DIR = Path("/fc-envd")
FC_VM_DIR = Path("/fc-vm")
SNAPSHOT_CACHE_DIR = Path("/mnt/snapshot-cache")


def harbor_ping_ok(base: str, *, timeout: int = 3) -> bool:
    """Return True only for an actual HTTP 200 from Harbor's ping endpoint (502 means still starting)."""

    result = run(
        [
            "curl",
            "-sk",
            "-o",
            "/dev/null",
            "-w",
            "%{http_code}",
            "-m",
            str(timeout),
            f"{base}/api/v2.0/ping",
        ],
        timeout=timeout + 2,
    )
    return (result.stdout or "").strip() == "200"


def ensure_envd_asset(source: Path, target: Path | None = None) -> str:
    """Restore ``/fc-envd/envd`` from the installed E2B bin directory."""

    target = target or (FC_ENVD_DIR / "envd")
    if not source.is_file():
        raise CliError(f"缺少 E2B envd 源文件: {source}")
    try:
        if target.is_file() and target.read_bytes() == source.read_bytes():
            return "已存在"
    except OSError:
        pass
    try:
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(source, target)
        target.chmod(0o755)
    except OSError as exc:
        raise CliError(f"恢复 E2B envd 资产失败（{target}）: {exc}") from exc
    return "已恢复"


def ensure_snapshot_cache(path: Path | None = None) -> str:
    """Ensure the tmpfs used by E2B template builds is mounted."""

    path = path or SNAPSHOT_CACHE_DIR
    try:
        path.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        raise CliError(f"创建 {path} 失败: {exc}") from exc
    if run(["mountpoint", "-q", str(path)], timeout=10).returncode == 0:
        return "已挂载"
    result = run(
        ["mount", "-t", "tmpfs", "-o", "size=65G", "tmpfs", str(path)],
        timeout=30,
    )
    if result.returncode != 0:
        detail = (result.stdout or "").strip()
        raise CliError(f"挂载 {path} tmpfs 失败: {detail[-200:]}")
    return "已挂载"


#: CNI arguments E2B needs (append whichever are missing).
#: Seconds to wait for the socket after a shared mux restart; 0 in tests.
MUX_READY_WAIT = 60.0
MUX_CNI_ARGS = (
    "--cni-enabled=true",
    "--cni-conf-dir=/etc/cni/net-e2b.d",
    "--cni-bin-dir=/opt/cni/bin",
    "--cni-ifname=eth0",
    "--cni-netns-dir=/var/run/netns",
)
#: Client config read by the E2B SDK/CLI; its teamApiKey is required for template builds.
E2B_SDK_CONFIG = Path("/root/.e2b/config.json")


def e2b_host_port_updates(current: dict[str, str] | None = None) -> dict[str, str]:
    """E2B host ports; Cube keeps 3000 / 6379 / 9000."""

    updates = {
        "API_PORT": str(E2B_API_PORT),
        "API_GRPC_PORT": str(E2B_API_GRPC_PORT),
        "REDIS_PORT": str(e2b_redis_port(current or {})),
        "MINIO_PORT": str(E2B_MINIO_PORT),
        "MINIO_CONSOLE_PORT": str(E2B_MINIO_CONSOLE_PORT),
        "EDGE_API_PORT": str(E2B_EDGE_API_PORT),
        "EDGE_PROXY_PORT": str(E2B_EDGE_PROXY_PORT),
        "EDGE_HEALTH_PORT": str(E2B_EDGE_HEALTH_PORT),
        "ORCHESTRATOR_PORT": str(E2B_ORCHESTRATOR_PORT),
        "ORCHESTRATOR_PROXY_PORT": str(E2B_ORCHESTRATOR_PROXY_PORT),
        "TEMPLATE_MANAGER_PORT": str(E2B_ORCHESTRATOR_PORT),
        "POSTGRES_PORT": str(E2B_POSTGRES_PORT),
        "DNS_PORT": str(E2B_DNS_PORT),
        "DOCKER_REVERSE_PROXY_PORT": str(E2B_DOCKER_PROXY_PORT),
        "HARBOR_HTTP_PORT": str(HARBOR_HTTP_PORT),
        "HARBOR_HTTPS_PORT": str(HARBOR_HTTPS_PORT),
    }
    endpoint = (current or {}).get("MINIO_ENDPOINT", "")
    if re.fullmatch(rf"\d+\.\d+\.\d+\.\d+:{CUBE_MINIO_PORT}", endpoint):
        # Keep $SERVER_IP unexpanded so the address is not baked into the config.
        updates["MINIO_ENDPOINT"] = f'"$SERVER_IP:{E2B_MINIO_PORT}"'
    elif endpoint:
        updates["MINIO_ENDPOINT"] = re.sub(
            rf":{CUBE_MINIO_PORT}(?!\d)",
            f":{E2B_MINIO_PORT}",
            endpoint,
            count=1,
        )
    return updates


def registry_host_for_docker(configured: str, cert_names: set[str], port: str) -> str:
    """Docker treats 127.0.0.0/8 as a plaintext registry, so use a non-loopback address for HTTPS login."""

    raw = (configured or "").strip()
    host = raw.split("/")[0]
    name = host.split(":")[0]
    if name and name not in _LOOPBACK_HOSTS:
        return host if ":" in host else f"{host}:{port}"
    addresses = sorted(
        item
        for item in cert_names
        if re.fullmatch(r"\d+\.\d+\.\d+\.\d+", item) and item not in _LOOPBACK_HOSTS
    )
    if not addresses:
        raise CliError("Harbor 证书没有可用的非回环地址，无法登录 HTTPS 仓库")
    return f"{addresses[0]}:{port}"


def image_names_from_env(
    values: dict[str, str],
    *,
    include_webhook: bool = False,
    redis_default: str = DEFAULT_E2B_REDIS_VERSION,
) -> list[str]:
    registry = values.get("REGISTRY_URL", "")
    if not registry:
        server_ip = values.get("SERVER_IP", "")
        https_port = values.get("HARBOR_HTTPS_PORT", "30443")
        project = values.get("REGISTRY_PROJECT") or values.get("HARBOR_PROJECT") or "e2b-orchestration"
        registry = f"{server_ip}:{https_port}/{project}" if server_ip else ""

    def qualify(image: str) -> str:
        if not image:
            return ""
        if "/" not in image and registry:
            image = f"{registry}/{image}"
        if ":" not in image.rsplit("/", 1)[-1]:
            image += ":latest"
        return image

    keys = ["API_DOCKER_IMAGE", "CLIENT_PROXY_DOCKER_IMAGE", "DB_MIGRATOR_DOCKER_IMAGE", "BUSYBOX_IMAGE"]
    if values.get("ENABLE_POSTGRES", "true").lower() == "true":
        keys.append("POSTGRES_DOCKER_IMAGE")
    if include_webhook or values.get("ENABLE_WEBHOOK", "false").lower() == "true":
        keys.append("WEBHOOK_DOCKER_IMAGE")
    result: list[str] = []
    for key in keys:
        value = qualify(values.get(key, ""))
        if value and value not in result:
            result.append(value)
    if values.get("ENABLE_REDIS", "true").lower() == "true":
        redis_version = values.get("REDIS_VERSION", redis_default)
        if registry:
            redis_image = f"{registry}/redis:{redis_version}"
            if redis_image not in result:
                result.append(redis_image)
    return result


def redis_recreate_template(source: str) -> str:
    documents = source.split("\n---\n")
    for index, document in enumerate(documents):
        if not re.search(r"^kind: Deployment\s*$", document, re.M):
            continue
        if not all(
            re.search(pattern, document, re.M)
            for pattern in (
                r"^  name: redis\s*$",
                r"^  replicas: 1\s*$",
                r"^      hostNetwork: true\s*$",
            )
        ):
            continue
        strategy = "  strategy:\n    type: Recreate\n    rollingUpdate: null\n"
        document, found = re.subn(
            r"^  strategy:[^\n]*\n(?:^ {4,}[^\n]*\n)*",
            strategy,
            document,
            count=1,
            flags=re.M,
        )
        if not found:
            document, found = re.subn(
                r"^spec:[ \t]*\n", "spec:\n" + strategy, document, count=1, flags=re.M
            )
        if not found:
            raise CliError("无法设置 E2B Redis Deployment 的 Recreate 策略")
        documents[index] = document
        return "\n---\n".join(documents)
    if any(re.search(r"^      hostNetwork: true\s*$", doc, re.M) for doc in documents):
        raise CliError(
            "无法识别使用宿主机网络的 Redis Deployment，请检查 E2B Helm chart"
        )
    return source


_WEBHOOK_TIMEOUT_HINT = """修复建议（kube-apiserver 访问集群内 .svc 的 webhook 被代理接管）：
  1) 备份：
     cp -a /etc/kubernetes/manifests/kube-apiserver.yaml \\
           /etc/kubernetes/manifests/kube-apiserver.yaml.bak.$(date +%s)
  2) 在 NO_PROXY 和 no_proxy 中追加 .svc,.cluster.local：
     sed -i 's#local,\\.local,#local,.local,.svc,.cluster.local,#g' \\
           /etc/kubernetes/manifests/kube-apiserver.yaml
  3) 等待 apiserver 自动重建就绪：
     kubectl get --raw /readyz
  4) 重新执行一键部署（建议加 --resume-from domain，从 S13 继续并自动执行后续步骤）

  可选：如果以后会重建集群（k8s-deploy.sh create/all 或 kubeadm init），
  建议同时把该配置持久化到 /etc/profile.d/proxy.sh，避免重新生成清单后丢失：
     sed -i 's#local,\\.local,#local,.local,.svc,.cluster.local,#g' /etc/profile.d/proxy.sh
"""


class E2BInstallRun(InstallRunBase):
    def __init__(
        self, request: InstallRequest, *, scope: frozenset[str], runner=None
    ) -> None:
        super().__init__(request, scope=scope, runner=runner)
        self.images_imported = False

    def step_functions(self) -> dict:
        return {
            "deps": self.install_system_dependencies,
            "bundle": self.verify_bundle,
            "backup": self.backup,
            "e2b_rpm": self.install_e2b_runtime,
            # Harbor install is reused by the KASandbox install flow.

            "harbor_start": self.start_harbor,
            "e2b_config": self.prepare_e2b_config,
            "harbor_project": self.ensure_harbor_project,
            "e2b_images": self.prepare_e2b_images,
            "e2b_workload": self.deploy_e2b_workload,
            "e2b_orchestrator": self.start_e2b_orchestrator,
            "e2b_credentials": self.sync_sdk_credentials,
            "optional": self.install_optional_components,
            "workers": self.distribute_workers,
            "domain": self.configure_domain,
            "e2b_verify": self.verify_e2b_install,
        }

    def step_checks(self) -> dict:
        """Success checks for each step, shown as the green ✓ on the panel."""

        def bundle_ok() -> bool:
            if "e2b" in self.scope:
                return (self.bundle / "SHA256SUMS").is_file() and bool(
                    repo_rpms(self.repo, "e2b-infra")
                )
            return True

        def deps_ok() -> bool:
            return all(
                shutil.which(command) is not None
                for command, _ in self.SYSTEM_DEPENDENCIES
            )

        def backup_ok() -> bool:
            return self.backup_dir is not None and self.backup_dir.is_dir()

        def rpm_ok() -> bool:
            return rpm_query("e2b-infra") != "missing"

        def harbor_running_ok() -> bool:
            return self._harbor_reachable()

        def config_ok() -> bool:
            values = read_env_file(E2B_ENV)
            return bool(values.get("SERVER_IP")) and bool(values.get("ORCHESTRATOR_STATIC_NODES"))

        def harbor_ok() -> bool:
            return self._harbor_project_exists()

        def images_ok() -> bool:
            compat = load_bundle_compat(self.bundle)
            required = image_names_from_env(
                read_env_file(E2B_ENV),
                include_webhook="e2b_webhook" in self._selected_optional(),
                redis_default=compat.e2b_redis_version,
            )
            if not required:
                return False
            available = self.crictl_images()
            return all(image in available for image in required)

        def workload_ok() -> bool:
            return run(["helm", "status", "e2b-api", "-n", "e2b"], timeout=15).returncode == 0

        def orchestrator_ok() -> bool:
            return (
                output(["systemctl", "is-active", "e2b-orchestrator"]) == "active"
                and wait_for_port(5008, timeout=5)
            )

        def verify_ok() -> bool:
            # The last step must be independently re-verifiable: RPM present + Orchestrator listening.
            return rpm_query("e2b-infra") != "missing" and wait_for_port(5008, timeout=5)

        def optional_ok() -> bool:
            return self._optional_installed()

        def workers_ok() -> bool:
            # Parse JSON instead of jsonpath: avoids shell quoting issues.
            payload = k8s_json(["get", "nodes"])
            items = payload.get("items", [])
            if not items:
                return False
            for item in items:
                conditions = item.get("status", {}).get("conditions", [])
                ready = next(
                    (cond for cond in conditions if cond.get("type") == "Ready"), None
                )
                if ready is None or ready.get("status") != "True":
                    return False
            return True

        def domain_ok() -> bool:
            return all(self._domain_status().values())

        def credentials_ok() -> bool:
            try:
                data = json.loads(E2B_SDK_CONFIG.read_text(encoding="utf-8") or "{}")
            except (OSError, json.JSONDecodeError):
                return False
            return bool(str(data.get("teamApiKey") or "").strip())

        return {
            "deps": deps_ok,
            "bundle": bundle_ok,
            "backup": backup_ok,
            "e2b_rpm": rpm_ok,
            "harbor_start": harbor_running_ok,
            "e2b_config": config_ok,
            "harbor_project": harbor_ok,
            "e2b_images": images_ok,
            "e2b_workload": workload_ok,
            "e2b_orchestrator": orchestrator_ok,
            "e2b_credentials": credentials_ok,
            "optional": optional_ok,
            "workers": workers_ok,
            "domain": domain_ok,
            "e2b_verify": verify_ok,
        }

    def steps(self) -> list:
        return self.build_steps(INSTALL_STEPS, self.step_functions(), self.step_checks())

    def install_e2b_runtime(self) -> list[tuple[str, str]]:
        """Install e2b-infra with rpm, then verify its Runtime files (shared /opt/e2b-infra/bin)."""
        current = rpm_query("e2b-infra")
        current_label = "未安装" if current == "missing" else current
        print(
            warning(
                f"安装 E2B Runtime 时会覆盖 KASandbox 的共享文件；当前版本：{current_label}",
            )
        )
        rpms = repo_rpms(self.repo, "e2b-infra")
        if not rpms:
            raise CliError("离线仓库缺少 e2b-infra RPM")
        # Old e2b-infra packages ship cri-multiplex and would overwrite the shared mux.
        mux_path = E2B_DIR / "bin" / "cri-multiplex"
        if self._rpm_payload_has(rpms[-1], mux_path):
            raise CliError(
                "检测到旧版 e2b-infra（RPM 仍包含 cri-multiplex）；请更新到最新版本"
            )
        self.runner.run(
            ["rpm", "-Uvh", "--replacefiles", "--replacepkgs", str(rpms[-1])],
            timeout=300,
        )
        installed = rpm_query("e2b-infra")
        if installed == "missing":
            raise CliError("e2b-infra RPM 安装后未找到")

        required = [
            "api",
            "client-proxy",
            "envd",
            "orchestrator",
            "migrator",
            "seed-db",
            "fc-netns-exec",
            "firecracker",
            "vmlinux.bin",
            "grpc_health_probe",
        ]
        for name in required:
            path = E2B_DIR / "bin" / name
            if not path.is_file():
                raise CliError(f"E2B Runtime 缺少文件: {path}")
            if name != "vmlinux.bin" and not os.access(path, os.X_OK):
                raise CliError(f"E2B Runtime 文件不可执行: {path}")
        problems = self._rpm_verify("e2b-infra")
        if problems:
            raise CliError(f"e2b-infra RPM 校验失败: {problems[0]}")
        notes = [
            ("已安装", installed),
            ("运行时文件", f"{len(required)} 项通过"),
            ("RPM 校验", "通过"),
        ]
        return notes

    def _harbor_cert_hosts(self, port: str, node_ip: str) -> set[str]:
        """Return usable IP/DNS names from the Harbor certificate SAN."""

        for host in (node_ip, "127.0.0.1"):
            if not host:
                continue
            # Harbor may be stopped after uninstall; probe with a hard timeout.
            try:
                result = run(
                    [
                        "bash",
                        "-c",
                        f"timeout 5 bash -c 'echo | openssl s_client -connect {host}:{port}"
                        f" -servername {host} 2>/dev/null | openssl x509 -noout -text 2>/dev/null'",
                    ],
                    timeout=10,
                )
            except CliError:
                continue
            if result.returncode != 0 or not result.stdout:
                continue
            ips = set(re.findall(r"IP Address:([0-9.]+)", result.stdout))
            names = set(re.findall(r"DNS:([^,\s]+)", result.stdout))
            if ips or names:
                return ips | names
        return set()

    def resolve_harbor_address(self, values: dict[str, str], node_ip: str) -> tuple[str, str]:
        """Determine (SERVER_IP, HARBOR_HOST), preferring a local address in the certificate SAN."""

        port = values.get("HARBOR_HTTPS_PORT") or "30443"
        candidates: list[str] = []
        for raw in (values.get("SERVER_IP", ""), values.get("HARBOR_HOST", "")):
            host = (raw or "").strip().split(":")[0]
            if host and "$" not in host and host not in candidates:
                candidates.append(host)
        if node_ip and node_ip not in candidates:
            candidates.append(node_ip)
        for address in sorted(local_addresses()):
            if address not in candidates and address not in ("::1", "localhost"):
                candidates.append(address)

        valid = self._harbor_cert_hosts(port, node_ip)
        # Loopback addresses cannot be SERVER_IP; keep them as a last resort.
        loopback = {"127.0.0.1", "::1", "localhost"}
        reachable = [c for c in candidates if c not in loopback]
        chosen = next((c for c in reachable if c in valid), None)
        if chosen is None:
            chosen = next((c for c in candidates if c in valid), None)
        if chosen is None:
            # Certificate unreadable (Harbor down or not self-signed): fall back to config or node IP.
            chosen = candidates[0] if candidates else node_ip
            print(warning(f"无法读取 Harbor 证书 SAN，沿用地址 {chosen}"))
        return chosen, f"{chosen}:{port}"

    def _harbor_reachable(self) -> bool:
        api, _user, _password, _project = self._harbor_endpoint()
        base = api.split("/api/")[0]
        return harbor_ping_ok(base, timeout=5)

    def _harbor_trust_note(self) -> tuple[str, str] | None:
        """Refresh system/containerd/Docker trust after Harbor cert changes (best effort)."""

        try:
            changed = sync_host_trust()
        except (CliError, OSError, ValueError):
            return None
        if not changed:
            return None
        return ("Harbor CA", f"已刷新 {len(changed)} 项")

    # -- Harbor bootstrap reused by other install flows --------------------------------
    @staticmethod
    def harbor_boot_for(runner, bundle: Path):
        """Build a Harbor install/start shim; ``bundle`` must point at the e2b bundle dir."""

        shim = object.__new__(E2BInstallRun)
        shim.bundle = bundle
        shim.runner = runner
        return shim

    def _ensure_harbor_ready(self) -> str:
        """Ensure Harbor is running; install it from the bundle if an old node lacks it."""

        state = self.ensure_harbor_running()
        if not self._harbor_reachable():
            # Old KASandbox installs may not have Harbor yet; install it once here.
            print(warning("Harbor 未就绪，按离线包补装"))
            self.install_harbor_from_bundle()
            state = self.ensure_harbor_running()
        if not self._harbor_reachable():
            raise CliError("Harbor 不可达（/api/v2.0/ping 未返回 200）")
        return state

    def start_harbor(self) -> list[tuple[str, str]]:
        """Confirm Harbor is up, refresh CA trust, then create the project."""

        state = self._ensure_harbor_ready()
        api, _user, _password, _project = self._harbor_endpoint()
        notes = [
            ("Harbor", state),
            ("访问地址", api.split("/api/")[0].split("://")[-1]),
            ("健康检查", "HTTP 200"),
        ]
        trust = self._harbor_trust_note()
        if trust:
            notes.append(trust)
        return notes

    def prepare_e2b_config(self) -> list[tuple[str, str]]:
        """Write .env from the current node and Harbor SAN (k8s + systemd mode)."""
        if not E2B_ENV.is_file():
            raise CliError(f"缺少 E2B 配置文件: {E2B_ENV}")
        # Start Harbor first so SERVER_IP/HARBOR_HOST can come from the certificate SAN.
        self._ensure_harbor_ready()
        node = local_k8s_node()
        node_name = node["name"]
        node_ip = node.get("address", "")
        if not node_ip:
            raise CliError(f"Kubernetes 节点 {node_name} 没有 InternalIP")

        values = read_env_file(E2B_ENV)
        https_port = values.get("HARBOR_HTTPS_PORT", "30443")
        project = values.get("REGISTRY_PROJECT") or values.get("HARBOR_PROJECT") or "e2b-orchestration"
        # On multi-NIC hosts the node InternalIP may not be in the cert; choose one that is.
        server_ip, harbor_host = self.resolve_harbor_address(values, node_ip)
        if server_ip in _LOOPBACK_HOSTS and node_ip:
            server_ip = node_ip
        harbor_host = registry_host_for_docker(
            harbor_host, self._harbor_cert_hosts(https_port, node_ip), https_port
        )
        updates = {
            "SERVER_IP": server_ip,
            "HARBOR_HOST": harbor_host,
            "HARBOR_HTTPS_PORT": https_port,
            "HARBOR_PROJECT": project,
            "REGISTRY_PROJECT": project,
            "DEPLOY_MODE": "k8s",
            "ORCHESTRATOR_TYPE": "systemd",
            "NODE_ID": node_name,
            "ORCHESTRATOR_STATIC_NODES": f"{node_name}={node_ip}",
            "E2B_FC_NETNS_EXEC_HELPER": str(E2B_DIR / "bin" / "fc-netns-exec"),
            "E2B_USE_FC_NETNS_EXEC_HELPER": "true",
            # Caches default to /tmp (tmpfs); pin them under /data so templates survive reboot.
            "LOCAL_TEMPLATE_STORAGE_BASE_PATH": str(E2B_TEMPLATE_STORAGE),
            "LOCAL_BUILD_CACHE_STORAGE_BASE_PATH": str(E2B_BUILD_CACHE_STORAGE),
            **e2b_host_port_updates(values),
        }
        for directory in (E2B_TEMPLATE_STORAGE, E2B_BUILD_CACHE_STORAGE):
            directory.mkdir(parents=True, exist_ok=True)
            directory.chmod(0o755)
        update_env_file(E2B_ENV, updates)
        values.update(updates)
        self.state.product("e2b")["node"] = {"name": node_name, "ip": node_ip}
        self.state.save()
        return [
            ("部署模式", "Kubernetes"),
            ("Orchestrator", "systemd"),
            ("节点", f"{node_name} / {node_ip}"),
            ("Harbor", harbor_host),
            ("配置文件", str(E2B_ENV)),
        ]

    def crictl_images(self) -> set[str]:
        raw = output(["crictl", "images", "-o", "json"], timeout=15)
        if not raw:
            return set()
        try:
            payload = json.loads(raw)
        except json.JSONDecodeError:
            return set()
        names: set[str] = set()
        for image in payload.get("images", []):
            for tag in image.get("repoTags", []) or []:
                names.add(tag)
            for tag in image.get("repoDigests", []) or []:
                names.add(tag.split("@", 1)[0])
        return names

    def _ensure_images_in_containerd(self, required: list[str]) -> None:
        """Ensure required images are in containerd, importing missing ones from docker."""

        available = self.crictl_images()
        missing = [name for name in required if name not in available]
        if not missing:
            return
        in_docker = [
            name
            for name in missing
            if run(["docker", "image", "inspect", name], timeout=10).returncode == 0
        ]
        if in_docker:
            fd, temp_name = tempfile.mkstemp(prefix="e2b-extra-", suffix=".tar")
            os.close(fd)
            temporary = Path(temp_name)
            try:
                self.runner.run(
                    ["docker", "save", "-o", str(temporary), *in_docker], timeout=1800
                )
                self.runner.run(
                    ["ctr", "-n", "k8s.io", "images", "import", str(temporary)],
                    timeout=1800,
                )
            finally:
                temporary.unlink(missing_ok=True)
        available = self.crictl_images()
        still = [name for name in required if name not in available]
        if still:
            raise CliError(
                "离线镜像包缺少镜像，且本机 Docker 中也没有：\n  "
                + "\n  ".join(still)
                + "\n请把镜像加入 bundle 的 images/e2b-images.tar，"
                "或在 .env 中关闭对应开关（如 ENABLE_WEBHOOK=false）"
            )

    @staticmethod
    def node_arch() -> str:
        """Image architecture expected by local docker/containerd (arm64 / amd64)."""

        machine = platform.machine().lower()
        if machine in ("aarch64", "arm64"):
            return "arm64"
        if machine in ("x86_64", "amd64"):
            return "amd64"
        return machine

    def prepare_e2b_images(self) -> list[tuple[str, str]]:
        """Import control-plane images into containerd and push them to Harbor."""
        values = read_env_file(E2B_ENV)
        node_ip = (local_k8s_node().get("address") or "").strip()
        port = values.get("HARBOR_HTTPS_PORT") or "30443"
        project = values.get("REGISTRY_PROJECT") or values.get("HARBOR_PROJECT") or "e2b-orchestration"
        harbor_host = registry_host_for_docker(
            values.get("HARBOR_HOST", ""), self._harbor_cert_hosts(port, node_ip), port
        )
        self._ensure_registry_reachable(harbor_host)
        updates = {"HARBOR_HOST": harbor_host, "REGISTRY_URL": f"{harbor_host}/{project}"}
        if node_ip and (values.get("SERVER_IP") or "") in _LOOPBACK_HOSTS | {""}:
            updates["SERVER_IP"] = node_ip
        update_env_file(E2B_ENV, updates)
        values.update(updates)
        compat = load_bundle_compat(self.bundle)
        required = image_names_from_env(
            values,
            include_webhook="e2b_webhook" in self._selected_optional(),
            redis_default=compat.e2b_redis_version,
        )
        if not required:
            raise CliError("无法从 .env 确定 E2B 容器镜像")

        archive = self.bundle / E2B_IMAGE_ARCHIVE
        source = "节点已有镜像"
        if archive.is_file():
            print(f"导入离线镜像：{archive}")
            self.runner.run(
                ["ctr", "-n", "k8s.io", "images", "import", str(archive)],
                timeout=1800,
            )
            self.images_imported = True
            source = archive.name
            if shutil.which("docker"):
                self.runner.run(["docker", "load", "-i", str(archive)], timeout=1800)
                for image in required:
                    self._align_loaded_image(image)
                self.docker_login(values)
                absent = [
                    image
                    for image in required
                    if run(["docker", "image", "inspect", image], timeout=15).returncode != 0
                ]
                wrong_arch = [
                    (image, arch)
                    for image in required
                    if image not in absent
                    for arch in [
                        output(
                            ["docker", "image", "inspect", image, "--format", "{{.Architecture}}"],
                            timeout=15,
                        ).strip()
                    ]
                    if arch and arch != self.node_arch()
                ]
                if wrong_arch:
                    detail = "、".join(f"{Path(name).name}={arch}" for name, arch in wrong_arch)
                    raise CliError(
                        f"离线包镜像架构不符（本机 {self.node_arch()}）：{detail}。"
                        "打包离线包的机器架构不对，需要 aarch64 版本；"
                        "amd64 镜像在 arm64 节点上既无法 unpack，运行也会失败"
                    )
                if absent:
                    raise CliError(
                        "离线包缺少镜像：" + "、".join(absent)
                        + "。docker 与 containerd 里都没有对应的 tag；"
                        "若启用了 e2b-webhook，请确认离线包的 "
                        f"{E2B_IMAGE_ARCHIVE} 含该镜像，或在可选组件里取消勾选 webhook"
                    )
                for image in required:
                    self.runner.run(["docker", "push", image], timeout=900)
                source = f"{archive.name}，已推送至 Harbor"
        else:
            missing = [name for name in required if name not in self.crictl_images()]
            if missing:
                docker_available = all(
                    run(["docker", "image", "inspect", name], timeout=10).returncode == 0
                    for name in missing
                )
                if not docker_available:
                    formatted = ", ".join(missing)
                    raise CliError(
                        "Kubernetes 缺少离线镜像且 bundle 中没有 "
                        f"{E2B_IMAGE_ARCHIVE}: {formatted}"
                    )
                fd, temp_name = tempfile.mkstemp(prefix="e2b-images-", suffix=".tar")
                os.close(fd)
                temporary = Path(temp_name)
                try:
                    self.runner.run(["docker", "save", "-o", str(temporary), *missing], timeout=1800)
                    self.runner.run(
                        ["ctr", "-n", "k8s.io", "images", "import", str(temporary)],
                        timeout=1800,
                    )
                    self.images_imported = True
                    source = "Docker 本地缓存"
                finally:
                    temporary.unlink(missing_ok=True)

        self._ensure_images_in_containerd(required)
        webhook_tag = ensure_webhook_chart_tag(
            runner=self.runner, target=webhook_image_tag(self.bundle)
        )
        return [
            ("镜像来源", source),
            ("镜像数量", f"{len(required)} 个"),
            ("Kubernetes 运行时", "containerd"),
            ("Webhook 镜像标签", webhook_tag),
        ]

    def _ensure_registry_reachable(self, host: str) -> None:
        """Add the certificate's registry IP to lo if absent, and make Docker trust its CA."""

        ip, _, port = host.partition(":")
        if re.fullmatch(r"\d+\.\d+\.\d+\.\d+", ip):
            listed = run(["ip", "-4", "-o", "addr", "show"], timeout=10)
            present = f" {ip}/" in (listed.stdout or "")
            if not present:
                added = run(["ip", "addr", "add", f"{ip}/32", "dev", "lo"], timeout=10)
                listed = run(["ip", "-4", "-o", "addr", "show"], timeout=10)
                present = f" {ip}/" in (listed.stdout or "")
                if added.returncode != 0 and not present:
                    raise CliError(f"无法在本机添加 Harbor 地址 {ip}")
        try:
            showed = run(
                [
                    "bash",
                    "-c",
                    f"timeout 5 bash -c 'echo | openssl s_client -showcerts"
                    f" -connect {ip}:{port or '30443'} 2>/dev/null'",
                ],
                timeout=10,
            )
        except CliError:
            return
        certs = re.findall(
            r"-----BEGIN CERTIFICATE-----.*?-----END CERTIFICATE-----",
            showed.stdout or "",
            re.S,
        )
        if not certs:
            return
        destination = Path(f"/etc/docker/certs.d/{host}")
        destination.mkdir(parents=True, exist_ok=True)
        ca_file = destination / "ca.crt"
        if not ca_file.is_file():
            ca_file.write_text("\n".join(certs) + "\n", encoding="utf-8")

    def _align_loaded_image(self, target: str) -> None:
        """Retarget offline image names from another node address to the current Harbor."""

        if "/" not in target:
            return
        tail = target.split("/", 1)[1]
        docker_images = output(["docker", "images", "--format", "{{.Repository}}:{{.Tag}}"], timeout=20)
        source = next(
            (
                line.strip()
                for line in docker_images.splitlines()
                if line.strip().endswith("/" + tail) and line.strip() != target
            ),
            "",
        )
        ctr_images = output(["ctr", "-n", "k8s.io", "images", "ls", "-q"], timeout=20)
        ctr_source = next(
            (
                line.strip()
                for line in ctr_images.splitlines()
                if line.strip().endswith("/" + tail) and line.strip() != target
            ),
            "",
        )
        if source:
            self.runner.run(["docker", "tag", source, target], timeout=60)
        elif ctr_source:
            # Only in containerd: export and docker load first, or docker push cannot find the tag.
            staged = Path(tempfile.mkdtemp(prefix="e2b-img-")) / "image.tar"
            exported = self.runner.run(
                ["ctr", "-n", "k8s.io", "images", "export", str(staged), ctr_source],
                timeout=600,
                check=False,
            )
            if exported.returncode == 0 and staged.is_file():
                self.runner.run(["docker", "load", "-i", str(staged)], timeout=600)
                self.runner.run(["docker", "tag", ctr_source, target], timeout=60)
            shutil.rmtree(staged.parent, ignore_errors=True)
        if ctr_source:
            self.runner.run(
                ["ctr", "-n", "k8s.io", "images", "tag", ctr_source, target],
                timeout=60,
                check=False,
            )

    @staticmethod
    def _docker_login_proxy_hint(detail: str) -> str:
        """Suggest NO_PROXY changes when docker login fails with proxy-like symptoms."""

        if re.search(
            r"gateway\s*time[- ]?out|\b504\b|i/o timeout|context deadline exceeded|"
            r"client\.timeout|proxyconnect|timed out|timeout",
            detail,
            re.I,
        ):
            return (
                "；疑似 docker 访问 Harbor 走了 HTTP 代理。请在 docker 的 systemd drop-in"
                "（/etc/systemd/system/docker.service.d/*.conf）的 NO_PROXY/no_proxy 中"
                "加入内网网段（如 127.0.0.0/8,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16），"
                "再 systemctl daemon-reload && systemctl restart docker 后重试"
            )
        return ""

    def docker_login(self, values: dict[str, str]) -> None:
        host = values.get("HARBOR_HOST", "")
        username = values.get("HARBOR_USERNAME", "")
        password = values.get("HARBOR_PASSWORD", "")
        if not host or not username or not password:
            return
        if host.split(":")[0] in _LOOPBACK_HOSTS:
            port = values.get("HARBOR_HTTPS_PORT") or "30443"
            host = registry_host_for_docker(host, self._harbor_cert_hosts(port, ""), port)
            self._ensure_registry_reachable(host)
        try:
            result = subprocess.run(
                ["docker", "login", host, "--username", username, "--password-stdin"],
                input=password + "\n",
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                text=True,
                timeout=60,
            )
        except subprocess.TimeoutExpired as exc:
            raise CliError(
                f"Harbor 登录超时（docker login {host}）"
                + self._docker_login_proxy_hint("i/o timeout")
            ) from exc
        detail = "\n".join(
            line for line in (result.stdout or "").splitlines() if "password" not in line.lower()
        )
        self.runner.log(f"docker login {host} --username {username} --password-stdin", detail)
        if result.returncode != 0:
            last = detail.strip().splitlines()[-1] if detail.strip() else "无输出"
            raise CliError(
                f"Harbor 登录失败: {last}" + self._docker_login_proxy_hint(detail)
            )

    def _ensure_orchestrator_wrapper(self, wrapper: Path) -> None:
        """Copy orchestrator-run.sh into bin/; the systemd unit's ExecStart needs it."""

        if wrapper.is_file():
            return
        for candidate in (
            E2B_DIR / "orchestrator-run.sh",
            self.bundle / "orchestrator-run.sh",
        ):
            if not candidate.is_file():
                continue
            wrapper.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(candidate, wrapper)
            os.chmod(wrapper, 0o755)
            print(f"已安装 Orchestrator 启动脚本：{candidate} → {wrapper}")
            return
        raise CliError(
            f"缺少 Orchestrator 启动脚本: {wrapper}；"
            f"期望它在 {E2B_DIR}/orchestrator-run.sh 或离线包根目录下"
        )

    def _ensure_runtime_assets(self) -> list[tuple[str, str]]:
        """Restore template-build runtime assets: /fc-envd/envd and /mnt/snapshot-cache."""

        notes = [
            ("envd 资产", ensure_envd_asset(E2B_DIR / "bin" / "envd")),
        ]
        try:
            FC_VM_DIR.mkdir(parents=True, exist_ok=True)
        except OSError as exc:
            raise CliError(f"创建 {FC_VM_DIR} 失败: {exc}") from exc
        notes.append(("模板缓存", ensure_snapshot_cache()))
        return notes

    @staticmethod
    def _nbd_devices() -> list[str]:
        """Existing /dev/nbd* device names."""

        return sorted(path.name for path in Path("/dev").glob("nbd*"))

    @staticmethod
    def _nbd_max_devices() -> int:
        """Loaded nbd module's nbds_max; 0 if not loaded or unreadable."""

        try:
            raw = Path("/sys/module/nbd/parameters/nbds_max").read_text(
                encoding="ascii"
            ).strip()
        except OSError:
            return 0
        try:
            return int(raw)
        except ValueError:
            return 0

    def _write_nbd_config(self) -> None:
        """Write nbd boot-load, device-count and udev config (idempotent)."""

        try:
            if not NBD_MODULES_CONF.is_file() or "nbd" not in NBD_MODULES_CONF.read_text(
                encoding="utf-8"
            ):
                NBD_MODULES_CONF.parent.mkdir(parents=True, exist_ok=True)
                NBD_MODULES_CONF.write_text("nbd\n", encoding="utf-8")
        except OSError:
            pass
        try:
            NBD_MODPROBE_CONF.parent.mkdir(parents=True, exist_ok=True)
            NBD_MODPROBE_CONF.write_text(
                f"options nbd nbds_max={NBD_MAX_DEVICES}\n", encoding="utf-8"
            )
        except OSError:
            pass
        try:
            rule = 'ACTION=="add|change", KERNEL=="nbd*", OPTIONS:="nowatch"\n'
            if not NBD_UDEV_RULE.is_file() or rule not in NBD_UDEV_RULE.read_text(
                encoding="utf-8"
            ):
                NBD_UDEV_RULE.parent.mkdir(parents=True, exist_ok=True)
                NBD_UDEV_RULE.write_text(rule, encoding="utf-8")
                run(["udevadm", "control", "--reload-rules"], timeout=20)
        except OSError:
            pass

    def _ensure_nbd_module(self) -> None:
        """Ensure nbd is loaded with nbds_max=4096 and no inotify watching."""

        current = self._nbd_max_devices()
        if current >= NBD_MAX_DEVICES:
            self._write_nbd_config()
            return
        if current:
            raise CliError(
                f"nbd 已加载但 nbds_max={current}，小于 KASandbox 要求的 "
                f"{NBD_MAX_DEVICES}；请先卸载 nbd 模块（确认无沙箱占用）后重试，"
                "或手工执行 modprobe -r nbd && modprobe nbd nbds_max=4096"
            )
        self._write_nbd_config()
        try:
            result = run(
                ["modprobe", "nbd", f"nbds_max={NBD_MAX_DEVICES}"], timeout=30
            )
        except OSError as exc:
            raise CliError(
                "Orchestrator 需要 NBD 设备（/dev/nbd*），但无法执行 modprobe nbd："
                f"{exc}。请先加载 nbd 内核模块（modprobe nbd nbds_max=4096）后重试"
            ) from exc
        if result.returncode != 0:
            message = (result.stdout or "").strip() or "modprobe nbd 无输出"
            raise CliError(
                "Orchestrator 需要 NBD 设备（/dev/nbd*），nbd 内核模块未加载："
                f"{message}。请先执行 modprobe nbd nbds_max=4096"
                "（并写入 /etc/modules-load.d/nbd.conf）后重试"
            )
        deadline = time.monotonic() + 5
        while not self._nbd_devices() and time.monotonic() < deadline:
            time.sleep(0.5)
        if not self._nbd_devices():
            raise CliError(
                "已执行 modprobe nbd，但未出现 /dev/nbd* 设备；"
                "请确认内核支持 NBD 并检查 udev 是否创建设备节点后重试"
            )

    def start_e2b_orchestrator(self) -> list[tuple[str, str]]:
        """Start systemd Orchestrator, wait for gRPC 5008, and restart the API Deployment."""
        unit = Path("/etc/systemd/system/e2b-orchestrator.service")
        wrapper = E2B_DIR / "bin" / "orchestrator-run.sh"
        if not unit.is_file():
            source = E2B_DIR / "e2b-orchestrator.service"
            if not source.is_file():
                raise CliError(f"缺少 systemd unit: {source}")
            unit.write_text(source.read_text(encoding="utf-8"), encoding="utf-8")
            os.chmod(unit, 0o644)
        asset_notes = self._ensure_runtime_assets()
        self._ensure_orchestrator_wrapper(wrapper)
        os.chmod(wrapper, 0o755)
        self._ensure_nbd_module()
        self.runner.run(["systemctl", "daemon-reload"])
        self.runner.run(["systemctl", "enable", "e2b-orchestrator"])
        print("启动 systemd Orchestrator，等待 gRPC 5008 就绪")
        self.runner.run(["systemctl", "restart", "e2b-orchestrator"])
        if not wait_for_port(5008, timeout=45):
            detail = output(["systemctl", "status", "e2b-orchestrator", "--no-pager", "-l"], timeout=5)
            hint = ""
            if self._nbd_max_devices() < NBD_MAX_DEVICES:
                hint = (
                    "（Orchestrator 依赖 NBD 设备：nbd 内核模块未加载或 "
                    f"nbds_max < {NBD_MAX_DEVICES}）"
                )
            raise CliError(f"Orchestrator 未监听 5008{hint}\n{detail}")
        api_exists = run(
            ["kubectl", "get", "deployment", "api", "-n", "e2b"],
            timeout=15,
        ).returncode == 0
        if api_exists:
            self.patch_recreate("api")
            print("重启 API 并等待就绪")
            self.runner.run(
                ["kubectl", "rollout", "restart", "deployment/api", "-n", "e2b"], timeout=60
            )
            self.runner.run(
                [
                    "kubectl",
                    "rollout",
                    "status",
                    "deployment/api",
                    "-n",
                    "e2b",
                    "--timeout=300s",
                ],
                timeout=330,
            )

        # createapikey only creates the default user; it does not build images.
        init_script = E2B_DIR / "deploy.sh"
        if init_script.is_file():
            self.runner.run(
                ["bash", str(init_script), "createapikey", "--type", "k8s"],
                cwd=E2B_DIR,
                timeout=300,
            )
        return [
            *asset_notes,
            ("systemd 服务", "e2b-orchestrator 运行中"),
            ("gRPC 端口", "5008 正在监听"),
        ]

    def _probe_api_key(self, api_key: str) -> str:
        """Hit /templates once with the key and return the HTTP status code."""

        probe = run(
            [
                "curl", "-sS", "-m", "10", "-o", "/dev/null", "-w", "%{http_code}",
                "-H", f"X-API-Key: {api_key}",
                f"http://127.0.0.1:{E2B_API_PORT}/templates",
            ],
            timeout=15,
        )
        return (probe.stdout or "").strip()

    def _secret_api_key(self) -> str:
        """Read the e2b-api-key Secret; empty string when the Secret is absent."""

        secret = run(
            [
                "kubectl", "-n", "e2b", "get", "secret", "e2b-api-key",
                "-o", "jsonpath={.data.api-key}",
            ],
            timeout=20,
        )
        encoded = (secret.stdout or "").strip()
        if secret.returncode != 0 or not encoded:
            return ""
        try:
            return base64.b64decode(encoded).decode("utf-8").strip()
        except (ValueError, UnicodeDecodeError):
            return ""

    def _config_api_key(self) -> tuple[str, dict[str, object]]:
        try:
            data = json.loads(E2B_SDK_CONFIG.read_text(encoding="utf-8") or "{}")
        except (OSError, json.JSONDecodeError):
            return "", {}
        if not isinstance(data, dict):
            return "", {}
        return str(data.get("teamApiKey") or "").strip(), data

    def _refresh_api_secret(self, api_key: str) -> bool:
        """Recreate the e2b-api-key Secret; failure is non-fatal (webhook may be disabled)."""

        removed = run(
            ["kubectl", "-n", "e2b", "delete", "secret", "e2b-api-key", "--ignore-not-found"],
            timeout=20,
        )
        if removed.returncode != 0:
            return False
        created = run(
            [
                "kubectl", "-n", "e2b", "create", "secret", "generic", "e2b-api-key",
                "--from-literal", f"api-key={api_key}",
            ],
            timeout=20,
        )
        return created.returncode == 0

    def sync_sdk_credentials(self) -> list[tuple[str, str]]:
        """Make the SDK config, e2b-api-key Secret and API use one usable team API Key."""

        secret_key = self._secret_api_key()
        config_key, data = self._config_api_key()
        candidates: list[tuple[str, str]] = []
        if secret_key:
            candidates.append(("e2b-api-key Secret", secret_key))
        if config_key and config_key != secret_key:
            candidates.append((E2B_SDK_CONFIG.name, config_key))
        if not candidates:
            raise CliError(
                "未找到 E2B team API Key：e2b-api-key Secret 与 "
                f"{E2B_SDK_CONFIG} 都没有可用值。请先执行 "
                "bash /opt/e2b-infra/deploy.sh createapikey --type k8s"
            )

        failures: list[str] = []
        api_key = ""
        origin = ""
        for label, key in candidates:
            code = self._probe_api_key(key)
            if code == "200":
                api_key, origin = key, label
                break
            failures.append(f"{label}={code or '无响应'}")
        if not api_key:
            raise CliError(
                "E2B team API Key 鉴权失败（GET /templates）: "
                + "、".join(failures)
                + "。请确认 API 已就绪，或重新执行 deploy.sh createapikey --type k8s"
            )

        data["teamApiKey"] = api_key
        E2B_SDK_CONFIG.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        E2B_SDK_CONFIG.write_text(
            json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
        )
        os.chmod(E2B_SDK_CONFIG, 0o600)

        notes: list[tuple[str, str]] = [
            ("API Key 来源", origin),
            ("SDK 配置", str(E2B_SDK_CONFIG)),
            ("API 校验", "GET /templates 返回 200"),
        ]
        if secret_key != api_key:
            # Refresh the Secret when missing or inconsistent with a usable key.
            notes.append(
                ("e2b-api-key Secret", "已按可用 API Key 刷新" if self._refresh_api_secret(api_key) else "刷新失败，不影响 SDK 凭据")
            )
        return notes

    def can_reuse_e2b_workload(
        self, charts: tuple[Path, ...], webhook_value: str
    ) -> bool:
        def documents(manifest: str) -> list[str]:
            return sorted(
                part.strip()
                for part in re.split(r"^---[ \t]*$", manifest, flags=re.M)
                if part.strip()
            )

        # Helm manifests may contain Secrets; compare them in memory only.
        installed = run(["helm", "get", "manifest", "e2b-api", "-n", "e2b"], timeout=30)
        if installed.returncode or not installed.stdout.strip():
            return False
        previous = documents(installed.stdout)
        deployments = k8s_json(["get", "deployments", "-n", "e2b"])
        ready = set()
        for deployment in deployments.get("items", []):
            metadata = deployment["metadata"]
            status = deployment.get("status", {})
            annotations = metadata.get("annotations", {})
            replicas = deployment["spec"].get("replicas", 1)
            if (
                annotations.get("meta.helm.sh/release-name") == "e2b-api"
                and annotations.get("meta.helm.sh/release-namespace") == "e2b"
                and status.get("observedGeneration") == metadata.get("generation")
                and metadata.get("generation") is not None
                and replicas > 0
                and all(
                    status.get(k) == replicas
                    for k in (
                        "replicas",
                        "updatedReplicas",
                        "readyReplicas",
                        "availableReplicas",
                    )
                )
                and not status.get("terminatingReplicas")
            ):
                ready.add(metadata["name"])
        for document in previous:
            if re.search(r"^kind: Deployment\s*$", document, re.M):
                match = re.search(
                    r"^metadata:\n(?:^ +[^\n]+\n)*?^  name: ([a-z0-9.-]+)\s*$",
                    document,
                    re.M,
                )
                if not match or match[1] not in ready:
                    return False
        if not {"api", "edge"} <= ready:
            return False
        for chart in charts:
            preview = run(
                [
                    "helm",
                    "template",
                    "e2b-api",
                    str(chart),
                    "-n",
                    "e2b",
                    "--is-upgrade",
                    "--no-hooks",
                    "--set",
                    webhook_value,
                ],
                timeout=60,
            )
            if preview.returncode:
                raise CliError("E2B Helm 清单预演失败，请检查离线 chart 和部署配置")
            if documents(preview.stdout) == previous:
                return True
        return False

    #: Node-role labels required by the E2B chart affinity;
    #: missing labels leave pods Pending.
    NODE_ROLE_LABELS = (
        "node-role.kubernetes.io/api",
        "node-role.kubernetes.io/postgres",
        "node-role.kubernetes.io/sandbox",
    )

    def _ensure_node_role_labels(self) -> str:
        """Add node-role labels required by the E2B chart; return which were added."""

        raw = output(["kubectl", "get", "nodes", "-o", "json"], timeout=20)
        if not raw:
            return ""
        try:
            nodes = json.loads(raw).get("items") or []
        except json.JSONDecodeError:
            return ""
        if not nodes:
            return ""

        missing: list[tuple[str, list[str]]] = []
        for node in nodes:
            labels = ((node.get("metadata") or {}).get("labels")) or {}
            absent = [role for role in self.NODE_ROLE_LABELS if role not in labels]
            if absent:
                name = (node.get("metadata") or {}).get("name", "")
                if name:
                    missing.append((name, absent))
        if not missing:
            return ""

        filled: list[str] = []
        for name, absent in missing:
            self.runner.run(
                ["kubectl", "label", "node", name, *[f"{role}=" for role in absent], "--overwrite"],
                timeout=60,
                check=False,
            )
            filled.extend(absent)
        return f"已补齐 {len(filled)} 个节点标签：" + "、".join(sorted(set(filled)))

    @staticmethod
    def _workload_deployments(legacy_webhook: bool) -> list[str]:
        """Re-query deployments after Helm, since the resource set may have changed."""
        deployments = output(
            [
                "kubectl",
                "get",
                "deployment",
                "-n",
                "e2b",
                "-o",
                "jsonpath={range .items[*]}{.metadata.name}{'\\n'}{end}",
            ],
            timeout=15,
        ).splitlines()
        targets = {"api", "edge"}
        if legacy_webhook:
            targets.add("e2b-webhook")
        return [name for name in deployments if name in targets]

    def deploy_e2b_workload(self) -> list[tuple[str, str]]:
        """Deploy the E2B control plane with Helm, using Recreate for hostNetwork services."""

        chart = E2B_DIR / "helm"
        if not (chart / "Chart.yaml").is_file():
            raise CliError(f"缺少 E2B Helm Chart: {chart}")
        role_labels = self._ensure_node_role_labels()
        if role_labels:
            print(role_labels)
        owner, webhook_objects = foreign_e2b_webhook()
        legacy_webhook = not owner and any(webhook_objects)
        if E2B_ENV.is_file():
            update_env_file(E2B_ENV, e2b_host_port_updates(read_env_file(E2B_ENV)))
        helm_status_raw = output(
            ["helm", "status", "e2b-api", "-n", "e2b", "-o", "json"],
            timeout=20,
        )
        release_status = ""
        if helm_status_raw:
            try:
                helm_status = json.loads(helm_status_raw)
            except json.JSONDecodeError:
                helm_status = {}
            release_status = str(helm_status.get("info", {}).get("status", ""))
            if release_status.startswith("pending-"):
                print(warning(f"清理未完成的 Helm 发布：{release_status}"))
                self.runner.run(
                    [
                        "helm",
                        "uninstall",
                        "e2b-api",
                        "-n",
                        "e2b",
                        "--wait",
                        "--timeout",
                        "5m",
                    ],
                    timeout=330,
                    check=False,
                )
        render_script = (
            "set -eu; "
            "set -a; source ./.env; set +a; "
            'export REGISTRY_URL="${SERVER_IP}:${HARBOR_HTTPS_PORT}/${REGISTRY_PROJECT}"; '
            "envsubst < ./helm/values-template.yaml > ./helm/values.yaml; "
            "rm -f ./helm/templates/clickhouse.yaml "
            "./helm/templates/logs-collector.yaml "
            "./helm/templates/otel-collector.yaml "
            "./helm/templates/loki.yaml"
        )
        self.runner.run(["bash", "-lc", render_script], cwd=E2B_DIR, timeout=60)
        webhook_value = f"webhook.enabled={str(legacy_webhook).lower()}"
        with tempfile.TemporaryDirectory(prefix="kasandbox-e2b-chart-") as directory:
            staged_chart = shutil.copytree(chart, Path(directory) / "helm")
            redis_template = staged_chart / "templates" / "redis.yaml"
            redis_source = (
                redis_template.read_text(encoding="utf-8")
                if redis_template.is_file()
                else ""
            )
            recreate_source = redis_recreate_template(redis_source)
            if recreate_source != redis_source:
                redis_template.write_text(recreate_source, encoding="utf-8")
            if release_status == "deployed" and self.can_reuse_e2b_workload(
                (chart, staged_chart), webhook_value
            ):
                return [("Helm 发布", "配置一致且已就绪，复用现有工作负载")]
            if legacy_webhook:
                self.adopt_helm_owned_resources("e2b-api", "e2b", ("webhook",))
            for deployment in self._workload_deployments(legacy_webhook):
                self.patch_recreate(deployment)
            print("部署 Helm 发布，先启动 Redis / PostgreSQL")
            self.runner.run(
                [
                    "helm",
                    "upgrade",
                    "--install",
                    "e2b-api",
                    str(staged_chart),
                    "--namespace",
                    "e2b",
                    "--create-namespace",
                    "--set",
                    webhook_value,
                ],
                timeout=600,
            )
        for dependency in ("redis", "postgres"):
            exists = (
                run(
                    ["kubectl", "get", "deployment", dependency, "-n", "e2b"],
                    timeout=15,
                ).returncode
                == 0
            )
            if exists:
                dependency_name = {"redis": "Redis", "postgres": "PostgreSQL"}.get(dependency, dependency)
                print(f"等待 {dependency_name} 就绪")
                self.runner.run(
                    [
                        "kubectl",
                        "rollout",
                        "status",
                        f"deployment/{dependency}",
                        "-n",
                        "e2b",
                        "--timeout=300s",
                    ],
                    timeout=330,
                )
        if self.images_imported:
            deployments = self._workload_deployments(legacy_webhook)
            for deployment in deployments:
                self.patch_recreate(deployment)
                if deployment == "edge" or "webhook" in deployment:
                    deployment_name = {"edge": "Edge"}.get(deployment, deployment)
                    print(f"更新并等待 {deployment_name} 就绪")
                    self.runner.run(
                        ["kubectl", "rollout", "restart", f"deployment/{deployment}", "-n", "e2b"],
                        timeout=60,
                    )
            for deployment in deployments:
                if deployment == "edge" or "webhook" in deployment:
                    self.runner.run(
                        [
                            "kubectl",
                            "rollout",
                            "status",
                            f"deployment/{deployment}",
                            "-n",
                            "e2b",
                            "--timeout=300s",
                        ],
                        timeout=330,
                    )
        notes = [
            ("Helm 发布", "e2b-api 已提交"),
            ("Redis / PostgreSQL", "已就绪"),
            ("API", "等待 Orchestrator 启动"),
        ]
        if owner:
            notes.append(("已有 Webhook", f"已保留 Helm 发布 {owner}"))
        return notes

    # -- Harbor project, Worker distribution and sandbox domain ------------------------------

    def _harbor_endpoint(self) -> tuple[str, str, str, str]:
        """Return (API base URL, username, password, project) for the K8S HTTPS Harbor."""

        values = read_env_file(E2B_ENV)
        node = local_k8s_node()
        node_ip = node.get("address", "")
        host = (values.get("HARBOR_HOST") or "").strip()
        if not host or host.startswith(":") or "$" in host:
            _server_ip, host = self.resolve_harbor_address(values, node_ip)
        user = values.get("HARBOR_USERNAME") or "admin"
        password = values.get("HARBOR_PASSWORD", "")
        project = (
            values.get("REGISTRY_PROJECT")
            or values.get("HARBOR_PROJECT")
            or "e2b-orchestration"
        )
        return f"https://{host}/api/v2.0", user, password, project

    def _harbor_project_exists(self) -> bool:
        """Whether Harbor GET /projects/<name> returns 200 with a project ``name``."""

        api, user, password, project = self._harbor_endpoint()
        result = run(
            ["curl", "-skf", "-u", f"{user}:{password}", f"{api}/projects/{project}"],
            timeout=30,
        )
        return result.returncode == 0 and '"name"' in result.stdout

    # -- Install Harbor from the offline bundle -------------------------------------------
    def _find_harbor_installer(self) -> Path | None:
        installers = sorted((self.bundle / "harbor").glob("harbor-offline-installer*.tgz"))
        if len(installers) > 1:
            raise CliError(f"{self.bundle}/harbor 中存在多个安装包，请仅保留一个版本")
        return installers[0] if installers else None

    def _harbor_yaml(
        self,
        workdir: Path,
        server_ip: str,
        https_port: str,
        data_dir: str,
        certs_dir: Path,
        http_port: str = "2900",
    ) -> None:
        """Generate harbor.yml like build.sh, but keep http on ``http_port`` to avoid port 80."""

        template = workdir / "harbor.yml.tmpl"
        if not template.is_file():
            raise CliError(f"Harbor 安装包缺少 harbor.yml.tmpl: {template}")
        lines = template.read_text(encoding="utf-8").splitlines(True)

        def section(name: str) -> tuple[int, int]:
            """Return the [start, end) line range of this top-level section."""

            begin = next(i for i, line in enumerate(lines) if line.rstrip("\n") == f"{name}:")
            stop = begin + 1
            while stop < len(lines) and (
                not lines[stop].strip() or lines[stop].startswith((" ", "\t"))
            ):
                stop += 1
            return begin, stop

        def put(name: str, key: str, value: str) -> None:
            begin, stop = section(name)
            pattern = re.compile(rf"^(#*\s*{re.escape(key)}:).*$")
            for index in range(begin + 1, stop):
                if pattern.match(lines[index]):
                    lines[index] = f"  {key}: {value}\n"
                    return
            lines.insert(begin + 1, f"  {key}: {value}\n")

        # hostname / data_volume (top-level keys)
        lines = [
            re.sub(r"^hostname: .*$", f"hostname: {server_ip}", line)
            for line in lines
        ]
        lines = [
            re.sub(r"^#*data_volume: .*$", f"data_volume: {data_dir}", line)
            for line in lines
        ]
        # Recompute section positions after editing top-level keys.
        put("http", "port", http_port)
        put("https", "port", https_port)
        put("https", "certificate", f"{certs_dir}/harbor.crt")
        put("https", "private_key", f"{certs_dir}/harbor.key")
        (workdir / "harbor.yml").write_text("".join(lines), encoding="utf-8")

    def _ensure_harbor_certs(self, workdir: Path, server_ip: str, certs_dir: Path) -> str:
        """Issue a Harbor certificate with harbor.cnf when missing."""

        crt, key = certs_dir / "harbor.crt", certs_dir / "harbor.key"
        if crt.is_file() and key.is_file():
            return "现有证书"
        cnf = Path("/opt/e2b-infra/dep/harbor.cnf")
        if not cnf.is_file():
            cnf = workdir.parent / "dep" / "harbor.cnf"
        if not cnf.is_file():
            raise CliError("缺少 harbor.cnf，无法签发 Harbor 证书")
        certs_dir.mkdir(parents=True, exist_ok=True)
        staged = certs_dir / "harbor.cnf"
        staged.write_text(
            cnf.read_text(encoding="utf-8").replace("{ip}", server_ip), encoding="utf-8"
        )
        result = run(
            [
                "openssl", "req", "-x509", "-nodes", "-days", "3650", "-newkey", "rsa:2048",
                "-keyout", str(key), "-out", str(crt),
                "-config", str(staged), "-extensions", "v3_req",
            ],
            timeout=120,
        )
        if result.returncode != 0 or not crt.is_file():
            raise CliError(f"签发 Harbor 证书失败: {(result.stdout or '')[-200:]}")
        return f"新签发 {crt}"

    @staticmethod
    def _docker_iptables_chain_missing() -> str:
        """Return the iptables table missing Docker's chain, or "" if OK (restart docker to fix)."""

        binaries = [
            name
            for name in ("iptables", "iptables-nft", "iptables-legacy")
            if shutil.which(name)
        ]
        if not binaries:
            return ""                     # no iptables to inspect; do not false-report
        for table in ("nat", "filter"):
            if not any(
                run([binary, "-t", table, "-S", "DOCKER"], timeout=10).returncode == 0
                for binary in binaries
            ):
                return table
        return ""

    @staticmethod
    def _require_docker_for_harbor(bundle: Path | None = None) -> None:
        """Check docker and docker-compose (v2) versions before Harbor install or start."""

        compat = load_bundle_compat(bundle)
        hint = (
            f"Harbor 需要 docker-{compat.min_docker_version} 与 "
            f"docker-compose v{compat.min_compose_version}；"
            f"离线包 dep/ 应包含 docker-{compat.min_docker_version}.tgz 与 "
            "docker-compose-linux-aarch64（可用 build.sh --download 补齐）"
        )
        if shutil.which("docker") is None:
            raise CliError(f"缺少 docker，无法安装/启动 Harbor。{hint}")
        try:
            info = run(["docker", "info"], timeout=20)
        except OSError as exc:
            raise CliError(
                f"无法执行 docker，Harbor 无法安装/启动：{exc}。{hint}"
            ) from exc
        if info.returncode != 0:
            tail = (info.stdout or "").strip().splitlines()
            detail = f"（{tail[-1][:200]}）" if tail else ""
            raise CliError(
                "docker 不可用（docker info 失败），Harbor 无法安装/启动。"
                f"{hint}；可先执行 systemctl start docker 后重试{detail}"
            )
        # Check the Docker version only when output is a plain version number.
        docker_version = run(
            ["docker", "version", "--format", "{{.Server.Version}}"], timeout=20
        )
        if docker_version.returncode == 0:
            actual = (docker_version.stdout or "").strip()
            if (
                actual
                and re.fullmatch(r"v?\d+(?:\.\d+){1,3}", actual)
                and not version_at_least(actual, compat.min_docker_version)
            ):
                raise CliError(
                    f"Docker 版本不满足要求（需要 >= {compat.min_docker_version}）："
                    f"{actual}。{hint}"
                )
        compose = shutil.which("docker-compose")
        if compose is not None:
            version = run([compose, "version"], timeout=20)
            text = (version.stdout or "").strip()
            if version.returncode != 0 or not version_at_least(
                text, compat.min_compose_version
            ):
                raise CliError(
                    f"docker-compose 版本不满足要求（需要 v{compat.min_compose_version}）："
                    f"{text or '未知'}。{hint}"
                )
            return
        plugin = run(["docker", "compose", "version"], timeout=20)
        if plugin.returncode != 0:
            raise CliError(
                f"缺少 docker-compose（需要 v{compat.min_compose_version}：独立二进制 docker-compose"
                f" 或 docker compose 插件）。{hint}"
            )
        plugin_text = (plugin.stdout or "").strip()
        if plugin_text and not version_at_least(plugin_text, compat.min_compose_version):
            raise CliError(
                f"docker compose 版本不满足要求（需要 v{compat.min_compose_version}）："
                f"{plugin_text}。{hint}"
            )

    def install_harbor_from_bundle(self) -> list[tuple[str, str]]:
        """Install a local Harbor from the offline bundle when it is unavailable."""

        api, _user, _password, _project = self._harbor_endpoint()
        base = api.split("/api/")[0]
        if harbor_ping_ok(base):
            notes = [("Harbor", "已在运行，跳过安装")]
            trust = self._harbor_trust_note()
            if trust:
                notes.append(trust)
            return notes

        self._require_docker_for_harbor(self.bundle)
        missing_table = self._docker_iptables_chain_missing()
        if missing_table:
            raise CliError(
                f"Docker 的 iptables 链被清空（{missing_table} 表缺少 DOCKER 链），"
                "Harbor 的 bridge 网络建不起来。先执行 systemctl restart docker "
                "重建链与规则（会短暂重启本机容器），再重跑安装"
            )

        installer = self._find_harbor_installer()
        if installer is None:
            raise CliError(
                "离线包里没有 Harbor 安装包（e2b/harbor/harbor-offline-installer-*.tgz）；"
                "请使用包含 e2b/harbor 的完整 kasandbox-package 仓库"
            )
        values = read_env_file(E2B_ENV) if E2B_ENV.is_file() else {}
        server_ip = (values.get("SERVER_IP") or "").strip() or local_k8s_node().get("address", "")
        https_port = (values.get("HARBOR_HTTPS_PORT") or "").strip() or "30443"
        data_dir = (values.get("HARBOR_DATA_DIR") or "").strip() or "/data"
        certs_dir = Path((values.get("HARBOR_CERTS_DIR") or "").strip() or "/etc/harbor/certs")
        if not server_ip:
            raise CliError("无法确定 SERVER_IP，Harbor 的 hostname 需要它（先配置 .env）")

        workdir = Path("/opt/e2b-infra")
        target = workdir / "harbor"
        if not (target / "install.sh").is_file():
            self.runner.run(
                ["tar", "-xzf", str(installer), "-C", str(workdir)], timeout=1800
            )
        if not (target / "install.sh").is_file():
            raise CliError(f"Harbor 安装包解压后缺少 install.sh: {target}")

        http_port = (values.get("HARBOR_HTTP_PORT") or "").strip() or "2900"
        self._harbor_yaml(target, server_ip, https_port, data_dir, certs_dir, http_port)
        certs = self._ensure_harbor_certs(target, server_ip, certs_dir)

        compose = "docker compose" if shutil.which("docker") else "docker-compose"
        self.runner.run(["bash", "-c", f"cd {target} && ./install.sh"], timeout=1800)
        deadline = time.monotonic() + 300
        while time.monotonic() < deadline:
            if harbor_ping_ok(base):
                notes = [
                    ("Harbor", f"{server_ip}:{https_port}，安装器 {installer.name}"),
                    ("证书", certs),
                    ("Compose", compose),
                ]
                trust = self._harbor_trust_note()
                if trust:
                    notes.append(trust)
                return notes
            time.sleep(5)
        raise CliError(f"Harbor 安装后 300s 仍不可达（{base}/api/v2.0/ping）；日志见 harbor 容器")

    def ensure_harbor_running(self) -> str:
        """Bring Harbor containers back up (uninstall stops them but keeps data)."""

        compose = E2B_HARBOR_COMPOSE
        api, _user, _password, _project = self._harbor_endpoint()
        base = api.split("/api/")[0]
        if not compose.is_file():
            # No compose: either an external Harbor is reachable, or local Harbor was never deployed.
            if harbor_ping_ok(base):
                return "使用外部 Harbor"
            raise CliError(
                f"Harbor 未部署且不可达：缺少 {compose}。"
                "先执行 build.sh --install 部署本地 Harbor"
                "（离线机需先 build.sh --download 取到 harbor-offline-installer），"
                "或把 .env 的 HARBOR_HOST 指向可用的外部 Harbor"
            )
        if harbor_ping_ok(base):
            return "已在运行"
        self._require_docker_for_harbor(self.bundle)
        binary = shutil.which("docker-compose") or shutil.which("docker")
        if not binary:
            raise CliError("Harbor 未运行且缺少 docker-compose")
        if Path(binary).name == "docker":
            args = [binary, "compose", "-f", str(compose), "up", "-d"]
        else:
            args = [binary, "-f", str(compose), "up", "-d"]
        self.runner.run(args, timeout=600, cwd=compose.parent)
        deadline = time.monotonic() + 180
        while time.monotonic() < deadline:
            if harbor_ping_ok(base):
                return "已重新启动"
            time.sleep(3)
        raise CliError("Harbor 启动后 180s 仍不可访问")

    def ensure_dnsmasq_registration(self) -> str:
        """Re-register *.e2b.app resolution in dnsmasq (cleaned up on uninstall)."""

        conf = E2B_DNSMASQ_CONF
        if not conf.is_file():
            raise CliError(f"缺少 dnsmasq 配置: {conf}")
        original = conf.read_text(encoding="utf-8")
        rules = {line.partition("#")[0].strip() for line in original.splitlines()}
        missing = [rule for rule in (E2B_DNS_LINE, "local=/e2b.app/") if rule not in rules]
        if missing:
            updated = original.rstrip("\n") + "\n"
            updated += "".join(f"{rule}  {E2B_DNS_MARKER}\n" for rule in missing)
            conf.write_text(updated, encoding="utf-8")
            try:
                self.runner.run(["dnsmasq", "--test"])
                self.runner.run(["systemctl", "restart", "dnsmasq"])
            except Exception:
                conf.write_text(original, encoding="utf-8")
                self.runner.run(["systemctl", "restart", "dnsmasq"], check=False)
                raise
        self.runner.run(["systemctl", "enable", "--now", "dnsmasq"])
        return "已注册"

    def ensure_host_resolver(self) -> None:
        """Check a sandbox hostname, rolling back resolv.conf on failure."""
        probe = "49983-kasandboxdomainprobe.e2b.app"
        if self._existing_ingress_domain_entry():
            return
        if output(["getent", "hosts", probe]).split()[:1] == ["127.0.0.1"]:
            return
        resolver = E2B_DNSMASQ_CONF.with_name("resolv.conf")
        if not resolver.is_file() or resolver.is_symlink():
            raise CliError("请在系统 DNS 管理器中将 *.e2b.app 指向本机入口")
        original = resolver.read_text(encoding="utf-8")
        if output(["systemctl", "is-active", "dnsmasq"]) != "active":
            raise CliError("dnsmasq 未运行")
        if any(line.split()[:2] == ["nameserver", "127.0.0.1"] for line in original.splitlines()):
            raise CliError("本机 dnsmasq 未正确解析 *.e2b.app")
        resolver.write_text(f"nameserver 127.0.0.1 {E2B_DNS_MARKER}\n" + original, encoding="utf-8")
        if output(["getent", "hosts", probe]).split()[:1] != ["127.0.0.1"]:
            resolver.write_text(original, encoding="utf-8")
            raise CliError("本机通配域名解析失败，已回退 resolv.conf")

    def ensure_harbor_project(self) -> list[tuple[str, str]]:
        """S7: create the Harbor project if it is missing."""

        harbor_note = self.ensure_harbor_running()
        api, user, password, project = self._harbor_endpoint()
        if self._harbor_project_exists():
            return [
                ("Harbor", f"{api.split('/api/')[0].split('://')[-1]}，{harbor_note}"),
                ("项目", f"{project}，已存在"),
            ]

        payload = json.dumps({"project_name": project, "public": True})
        result = run(
            [
                "curl",
                "-sk",
                "-X",
                "POST",
                "-H",
                "Content-Type: application/json",
                "-u",
                f"{user}:{password}",
                "-d",
                payload,
                f"{api}/projects",
            ],
            timeout=60,
        )
        body = (result.stdout or "").strip()
        # Harbor returns CONFLICT when the project already exists; treat it as success.
        if "CONFLICT" not in body and not self._harbor_project_exists():
            raise CliError(f"创建 Harbor 项目 {project} 失败: {body[:200]}")
        state = "已存在" if "CONFLICT" in body else "已创建"
        return [("Harbor", api.split("/api/")[0].split("://")[-1]), ("项目", f"{project}，{state}")]

    # -- Optional components: ingress-nginx prerequisite checks -----------------------------

    @staticmethod
    def _manifest_images(manifest: Path) -> list[str]:
        """Extract image references from the manifest (stripping @sha256 digests)."""

        images: list[str] = []
        try:
            lines = manifest.read_text(encoding="utf-8").splitlines()
        except OSError:
            return images
        pattern = re.compile(r"^-?\s*image:\s*(.+)$")
        for line in lines:
            match = pattern.match(line.strip())
            if not match:
                continue
            reference = match.group(1).strip().strip('"\'')
            reference = reference.split("@", 1)[0]
            if reference and reference not in images:
                images.append(reference)
        return images

    @staticmethod
    def _node_images() -> set[str]:
        """Set of repo:tags already in node containerd."""

        raw = output(["crictl", "images", "-o", "json"], timeout=20)
        if not raw:
            return set()
        try:
            payload = json.loads(raw)
        except json.JSONDecodeError:
            return set()
        names: set[str] = set()
        for image in payload.get("images", []):
            for tag in image.get("repoTags", []) or []:
                names.add(tag)
        return names

    def _require_images(
        self, images: list[str], available: set[str] | None = None
    ) -> None:
        """Fail before changing the cluster if required images are missing from the node."""

        if not images:
            return
        if available is None:
            available = self._node_images()
        missing = [image for image in images if image not in available]
        if missing:
            raise CliError(
                "节点缺少 ingress-nginx 镜像，离线环境无法拉取：\n  "
                + "\n  ".join(missing)
                + "\n请先把镜像导入节点（ctr -n k8s.io images import <tar>），"
                "或取消勾选 ingress-nginx 使用集群已有入口"
            )

    def _align_manifest_images(
        self, images: list[str], available: set[str] | None = None
    ) -> list[str]:
        """Tag locally available images to match manifest names by repo suffix and tag."""

        if available is None:
            available = self._node_images()
        notes: list[str] = []
        for want in images:
            if want in available:
                continue
            repo, _, tag = want.rpartition(":")
            if not repo or not tag:
                continue
            suffix = "/".join(repo.split("/")[-2:]) + ":" + tag
            candidates = sorted(item for item in available if item.endswith(suffix))
            if len(candidates) != 1:
                # 0 matches: absent; multiple: ambiguous, so let validation report it.
                continue
            result = run(
                ["ctr", "-n", "k8s.io", "images", "tag", candidates[0], want],
                timeout=60,
            )
            if result.returncode == 0:
                available.add(want)
                notes.append(f"{candidates[0]} → {want}")
        return notes

    @staticmethod
    def _manifest_without_digests(manifest: Path) -> Path:
        """Return a manifest copy without ``@sha256:`` digests so kubelet resolves tags locally."""

        text = manifest.read_text(encoding="utf-8")
        stripped = re.sub(r"@sha256:[0-9a-f]{64}", "", text)
        if stripped == text:
            return manifest
        directory = Path(tempfile.mkdtemp(prefix="kasandbox-ingress-"))
        target = directory / manifest.name
        target.write_text(stripped, encoding="utf-8")
        return target

    def _ingress_ready(self) -> bool:
        """Whether the controller Deployment has at least one ready replica."""

        payload = k8s_json(["get", "deployment", "ingress-nginx-controller", "-n", "ingress-nginx"])
        status = payload.get("status", {}) or {}
        try:
            return int(status.get("readyReplicas", 0) or 0) >= 1
        except (TypeError, ValueError):
            return False

    # -- Optional components (checkbox selection in the install UI) --------------------------

    def _selected_optional(self) -> list[str]:
        chosen = set(self.request.optional or ())
        return [component.id for component in OPTIONAL_COMPONENTS if component.id in chosen]

    @staticmethod
    def _rpm_payload_has(rpm: Path, target: Path) -> bool:
        """Whether the RPM file list contains the target path."""
        result = run(["rpm", "-qp", "--list", str(rpm)], timeout=30, check=True)
        wanted = {str(target), str(target.resolve())}
        return any(line.strip() in wanted for line in (result.stdout or "").splitlines())

    @staticmethod
    def _mux_socket_path(endpoint: str) -> Path:
        return Path(str(endpoint).removeprefix("unix://"))

    def _mux_cri_ready(self, endpoint: str) -> bool:
        """Whether the CRI socket exists and crictl can connect."""

        if not self._mux_socket_path(endpoint).exists():
            return False
        result = run(
            ["crictl", "--runtime-endpoint", str(endpoint), "version"],
            timeout=20,
        )
        return result.returncode == 0

    def _restart_shared_mux(self, endpoint: str) -> bool:
        """Restart the shared mux once when its socket path was lost."""

        active = run(["systemctl", "is-active", "cri-multiplex"], timeout=30).stdout.strip()
        if active != "active":
            return False
        socket_path = self._mux_socket_path(endpoint)
        print(warning(f"cri-multiplex 在运行但 CRI socket 不可用，路径 {socket_path}；正在重启共享 cri-multiplex"))
        restart = run(["systemctl", "restart", "cri-multiplex"], timeout=120)
        if restart.returncode != 0:
            return False
        deadline = time.monotonic() + MUX_READY_WAIT
        while time.monotonic() < deadline:
            if socket_path.exists():
                return True
            time.sleep(2)
        return False

    def _rpm_verify(self, package: str) -> list[str]:
        """rpm -V, ignoring cri-multiplex differences shared with other RPMs."""

        exec_path = str(E2B_DIR / "bin" / "cri-multiplex")
        result = run(["rpm", "-V", package], timeout=60)
        return [
            line
            for line in (result.stdout or "").splitlines()
            if line.strip() and exec_path not in line
        ]

    def merge_cni_into_shared_mux(self, mux_cmdline: list[str]) -> str:
        """Append missing E2B CNI args to the shared cri-multiplex, keeping other products' switches."""

        binary = mux_cmdline[0] if mux_cmdline else "/opt/e2b-infra/bin/cri-multiplex"
        current = list(mux_cmdline[1:])
        have = " ".join(current)
        missing = [
            arg
            for arg in MUX_CNI_ARGS
            if not any(
                arg.split("=")[0] in item and item.startswith(arg.split("=")[0])
                for item in current
            )
            and arg.split("=")[0] not in have
        ]
        if not missing:
            return "共享 cri-multiplex 已带 E2B CNI 参数"
        merged = current + missing
        MUX_CNI_DROPIN.parent.mkdir(parents=True, exist_ok=True)
        MUX_CNI_DROPIN.write_text(
            "[Service]\nExecStart=\nExecStart="
            + shlex.join([binary, *merged])
            + "\n",
            encoding="utf-8",
        )
        print(warning(f"已为共享 cri-multiplex 追加 CNI 参数：{' '.join(missing)}"))
        self.runner.run(["systemctl", "daemon-reload"], timeout=60)
        self.runner.run(["systemctl", "restart", "cri-multiplex"], timeout=120)
        deadline = time.monotonic() + MUX_READY_WAIT
        while time.monotonic() < deadline:
            if Path("/run/cri-multiplex.sock").exists():
                break
            time.sleep(2)
        return "共享 cri-multiplex 已启用 E2B CNI"

    def reuse_e2b_multiplex(self) -> bool:
        result = run(
            ["systemctl", "show", "cri-multiplex", "--property=LoadState", "--value"],
            timeout=10,
        )
        if result.stdout.strip() == "not-found":
            return False
        if result.returncode or result.stdout.strip() != "loaded":
            raise CliError("无法确定现有 cri-multiplex 状态，请先核对共享运行时")

        def running_args(unit: str) -> list[str] | None:
            """Return the running process cmdline, or None when the service is not running."""

            pid = output(["systemctl", "show", unit, "--property=MainPID", "--value"], timeout=10)
            if not pid.isdecimal() or int(pid) <= 1:
                return None
            return [
                os.fsdecode(arg)
                for arg in (Path("/proc") / pid / "cmdline").read_bytes().split(b"\0")
                if arg
            ]

        from .agentenv_host import split_flags

        mux_cmdline = running_args("cri-multiplex")
        if mux_cmdline is None:
            # Unit exists but is not running; let the deployment script start it.
            return False
        mux_args = mux_cmdline[1:]
        _, options = split_flags(mux_args, {"socket", "cni-conf-dir"})
        endpoint = "unix://" + options.get("socket", "/run/cri-multiplex.sock")

        kubelet_cmdline = running_args("kubelet")
        if kubelet_cmdline is None:
            raise CliError("kubelet 未运行，请先恢复节点后再安装可选组件")
        _, kubelet = split_flags(kubelet_cmdline[1:], {"container-runtime-endpoint"})
        if kubelet.get("container-runtime-endpoint") != endpoint:
            # kubelet is not connected yet; the deployment script below handles that.
            return False

        cni_enabled = {"-cni-enabled", "--cni-enabled", "-cni-enabled=true", "--cni-enabled=true"}
        conf_dir = options.get("cni-conf-dir")
        has_conf = bool(conf_dir) and (
            any(Path(conf_dir).glob("*.conflist")) or any(Path(conf_dir).glob("*.conf"))
        )
        if not cni_enabled.intersection(mux_args) or not has_conf:
            # Serving other products without E2B CNI: append missing args (keeping their
            # switches) and restart the shared runtime once.
            conf_dir = Path(options.get("cni-conf-dir") or "/etc/cni/net-e2b.d")
            if any(conf_dir.glob("*.conflist")) or any(conf_dir.glob("*.conf")):
                self.merge_cni_into_shared_mux(mux_cmdline)
            else:
                raise CliError(
                    "现有 cri-multiplex 已在为其它产品服务，但 E2B CNI 配置 "
                    f"({conf_dir}) 还不存在；请先运行 k8s-deploy.sh cri-multiplex "
                    "或在维护窗口配置共享 CRI"
                )
        # A restart may unlink the socket while the process still runs; verify crictl first.
        if not self._mux_cri_ready(endpoint):
            self._restart_shared_mux(endpoint)
        if not self._mux_cri_ready(endpoint):
            socket_path = self._mux_socket_path(endpoint)
            raise CliError(
                f"cri-multiplex 的 CRI socket 不可用（{endpoint}）："
                f"{socket_path} 不存在或无法连接；请检查 cri-multiplex 服务后重试"
            )
        for handler in ("e2b", "android"):
            args = ["kubectl", "get", "runtimeclass", handler, "--ignore-not-found", "-o", "json"]
            result = run(args, timeout=15, check=True)
            if not result.stdout.strip():
                with tempfile.TemporaryDirectory(prefix="e2b-runtimeclass.") as directory:
                    manifest = Path(directory) / "runtimeclass.json"
                    manifest.write_text(json.dumps({
                        "apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass",
                        "metadata": {"name": handler}, "handler": handler,
                    }), encoding="utf-8")
                    self.runner.run(["kubectl", "create", "-f", str(manifest)], timeout=20)
            elif json.loads(result.stdout).get("handler") != handler:
                raise CliError(f"已有 RuntimeClass {handler} 的 handler 配置不一致")
        return True

    def install_optional_components(self) -> list[tuple[str, str]]:
        """S12: install selected optional components in order (cri-multiplex switches kubelet)."""

        selected = self._selected_optional()
        if not selected:
            return [("可选组件", "未选择，跳过")]

        owner, objects = foreign_e2b_webhook() if "e2b_webhook" in selected else ("", [])
        if owner and registers_e2b_admission(objects[2]):
            raise CliError(
                f"现有 Helm 发布 {owner} 仍处理 E2B 准入，请先将其准入范围限定到 AgentENV"
            )
        notes: list[tuple[str, str]] = []
        if "ingress_nginx" in selected:
            from .cube import ensure_cube_proxy_ports

            # Cube not installed/running: skip immediately, leaving 80 for ingress.
            cube_note = ensure_cube_proxy_ports(self.runner)
            if re.fullmatch(r"\d+/\d+", cube_note):
                cube_note = f"端口 {cube_note}"
            notes.append(("cube-proxy", cube_note))
            manifest = E2B_DIR / "dep" / "ingress-nginx.yaml"
            if not manifest.is_file():
                raise CliError(f"缺少 ingress-nginx 清单: {manifest}")
            if self._ingress_ready():
                notes.append(("ingress-nginx", "已就绪，跳过"))
                self._disable_ingress_host_network()
            else:
                # Verify images first so nothing gets stuck in ImagePullBackOff.
                images = self._manifest_images(manifest)
                available = self._node_images()
                if [image for image in images if image not in available]:
                    archive = self.bundle / OPTIONAL_IMAGE_ARCHIVES.get("ingress_nginx", "")
                    if archive.is_file():
                        # The bundle carries the image; import it locally without network.
                        self.runner.run(
                            [
                                "ctr", "-n", "k8s.io", "images", "import",
                                "--platform", "linux/arm64", str(archive),
                            ],
                            timeout=900,
                            check=False,
                        )
                        # Re-read node images after import so _align_manifest_images can
                        # add the manifest's registry alias.
                        available = self._node_images()
                        for note in self._align_manifest_images(images, available):
                            notes.append(("镜像标签", note))
                self._require_images(images, available)
                # Admission Jobs have immutable specs; delete them before reapplying
                # when the image reference changes (digest -> tag).
                self.runner.run(
                    [
                        "kubectl", "delete", "job", "-n", "ingress-nginx",
                        "ingress-nginx-admission-create", "ingress-nginx-admission-patch",
                        "--ignore-not-found",
                    ],
                    timeout=120,
                    check=False,
                )
                effective = self._manifest_without_digests(manifest)
                self.runner.run(["kubectl", "apply", "-f", str(effective)], timeout=300)
                self.runner.run(
                    [
                        "kubectl", "rollout", "status",
                        "deployment/ingress-nginx-controller",
                        "-n", "ingress-nginx",
                        "--timeout=300s",
                    ],
                    timeout=330,
                )
                # Disable hostNetwork after install: admission :8443 would clash with cube-egress.
                self._disable_ingress_host_network()
                if not self._ingress_ready():
                    raise CliError("ingress-nginx 控制器未就绪（检查镜像与 80 端口占用）")
                notes.append(("ingress-nginx", "已部署并就绪"))
                # Record ownership so uninstall only removes ingress deployed by this tool.
                self.state.product("e2b")["owned_ingress_nginx"] = True
                self.state.save()

        if "cri_multiplex" in selected:
            if self.reuse_e2b_multiplex():
                notes.append(("cri-multiplex", "已复用共享 CRI"))
            else:
                script = E2B_DIR / "k8s-deploy.sh"
                if not script.is_file():
                    raise CliError(f"缺少 k8s-deploy.sh: {script}")
                print(warning("cri-multiplex 会切换 kubelet 的运行时端点并重启 kubelet"))
                self.runner.run(["bash", str(script), "cri-multiplex"], cwd=E2B_DIR, timeout=600)
                self.runner.run(["bash", str(script), "kubelet-endpoint"], cwd=E2B_DIR, timeout=600)
                notes.append(("cri-multiplex", "已部署并切换 kubelet"))

        if "e2b_webhook" in selected:
            if not owner and any(objects):
                # Keep an existing E2B Webhook in production use; avoid a second admission install.
                notes.append(("e2b-webhook", "已保留现有 E2B Webhook"))
            else:
                install_e2b_webhook(
                    E2B_DIR / "helm",
                    self.runner,
                    chart_version=load_bundle_compat(self.bundle).e2b_webhook_chart_version,
                )
                notes.append(("e2b-webhook", f"已部署独立 Helm 发布 {E2B_WEBHOOK_RELEASE}"))

        return notes

    def _optional_installed(self) -> bool:
        """Verify selected components are ready; unselected ones count as passed."""

        selected = self._selected_optional()
        if "ingress_nginx" in selected:
            if not self._ingress_ready():
                return False
        if "cri_multiplex" in selected:
            if output(["systemctl", "is-active", "cri-multiplex"]) != "active":
                return False
            if not Path("/run/cri-multiplex.sock").exists():
                return False
            if not output(
                ["crictl", "--runtime-endpoint", "unix:///run/cri-multiplex.sock", "version"],
                timeout=20,
            ):
                return False
            runtimeclasses = output(["kubectl", "get", "runtimeclass", "-o", "name"], timeout=15)
            if "e2b" not in runtimeclasses:
                return False
        if "e2b_webhook" in selected:
            owner, objects = foreign_e2b_webhook()
            name = "e2b-webhook" if not owner and any(objects) else E2B_WEBHOOK_RELEASE
            deployment = k8s_json(["get", "deployment", name, "-n", "e2b"])
            if not deployment.get("status", {}).get("availableReplicas"):
                return False
        return True

    def _wait_nodes_ready(self, timeout: float = 180) -> list[str]:
        """Wait until all nodes are Ready; return names still not Ready after timeout."""

        deadline = time.monotonic() + timeout
        while True:
            payload = k8s_json(["get", "nodes"])
            pending: list[str] = []
            for item in payload.get("items", []):
                name = str(item.get("metadata", {}).get("name", ""))
                conditions = item.get("status", {}).get("conditions", [])
                ready = next(
                    (c for c in conditions if c.get("type") == "Ready"), None
                )
                if ready is None or ready.get("status") != "True":
                    pending.append(name or "<unknown>")
            if not pending or time.monotonic() >= deadline:
                return pending
            time.sleep(5)

    def distribute_workers(self) -> list[tuple[str, str]]:
        """S13: distribute to Worker nodes (all nodes except the current one)."""

        # If S13 switched the kubelet endpoint, nodes are briefly NotReady; wait for recovery.
        not_ready = self._wait_nodes_ready()
        if not_ready:
            raise CliError(
                "等待节点就绪超时，以下节点仍非就绪："
                + "、".join(not_ready)
                + "；请检查 kubelet / cri-multiplex 状态后重试"
            )

        script = E2B_DIR / "deploy-worker.sh"
        payload = k8s_json(["get", "nodes"])
        nodes = [
            str(item.get("metadata", {}).get("name", ""))
            for item in payload.get("items", [])
        ]
        current = local_k8s_node().get("name", "")
        workers = [name for name in nodes if name.strip() and name != current]
        if not workers:
            return [("Worker 节点", "单节点部署，无需分发")]
        if not script.is_file():
            raise CliError(f"缺少 Worker 分发脚本: {script}")
        for worker in workers:
            print(f"正在分发 Worker 节点：{worker}")
            self.runner.run(["bash", str(script), worker], cwd=E2B_DIR, timeout=1800)
        return [("Worker 节点", f"已分发 {'、'.join(workers)}")]

    def _disable_ingress_host_network(self) -> None:
        """Disable hostNetwork on ingress-nginx (exposes admission :8443; apply cannot clear it)."""

        self.runner.run(
            [
                "kubectl", "-n", "ingress-nginx", "patch", "deployment",
                "ingress-nginx-controller", "--type=merge", "-p",
                json.dumps(
                    {
                        "spec": {
                            "template": {
                                "spec": {
                                    "hostNetwork": False,
                                    "dnsPolicy": "ClusterFirst",
                                }
                            }
                        }
                    }
                ),
            ],
            timeout=120,
        )
        self.runner.run(
            [
                "kubectl", "rollout", "status",
                "deployment/ingress-nginx-controller",
                "-n", "ingress-nginx", "--timeout=300s",
            ],
            timeout=330,
        )

    def _ingress_http_upstream(self) -> str:
        """Return ingress ClusterIP:80 as the host-80 upstream when ingress is ready."""

        if not self._ingress_ready():
            return ""
        cluster_ip = output(
            [
                "kubectl", "-n", "ingress-nginx", "get", "service",
                "ingress-nginx-controller", "-o", "jsonpath={.spec.clusterIP}",
            ],
            timeout=10,
        ).strip()
        try:
            address = str(ipaddress.IPv4Address(cluster_ip))
        except ValueError:
            return ""
        return f"{address}:{INGRESS_HTTP_PORT}"

    def _socat_edge_http_entry(self, node_ip: str, upstream: str) -> str:
        """Without nginx, use socat + systemd to forward host 80 to upstream."""

        socat = shutil.which("socat")
        if not socat:
            raise CliError(
                "80 端口无人监听，本机既没有 nginx 也没有 socat 可做 80 转发；"
                "请安装 nginx 或 socat（离线包系统依赖已含 socat）"
            )
        unit = E2B_EDGE_HTTP_ENTRY_UNIT
        unit.parent.mkdir(parents=True, exist_ok=True)
        unit.write_text(
            "[Unit]\n"
            "Description=E2B edge HTTP entry (host :80 -> ingress/edge)\n"
            "After=network-online.target\n"
            "Wants=network-online.target\n"
            "\n"
            "[Service]\n"
            "Type=simple\n"
            f"ExecStart={socat} TCP-LISTEN:{INGRESS_HTTP_PORT},fork,reuseaddr "
            f"TCP:{upstream}\n"
            "Restart=always\n"
            "RestartSec=2\n"
            "\n"
            "[Install]\n"
            "WantedBy=multi-user.target\n",
            encoding="utf-8",
        )
        self.runner.run(["systemctl", "daemon-reload"], timeout=30)
        self.runner.run(["systemctl", "enable", "--now", "e2b-edge-http-entry"], timeout=60)
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            if port_is_listening(INGRESS_HTTP_PORT, node_ip) or port_is_listening(
                INGRESS_HTTP_PORT, "127.0.0.1"
            ):
                return f"{INGRESS_HTTP_PORT} → {upstream}，socat"
            time.sleep(1)
        raise CliError("已启动 e2b-edge-http-entry（socat），但宿主 80 仍未监听")

    def ensure_edge_http_entry(self) -> str:
        """Forward host 80 to ingress (or edge) when nothing listens on 80, without hostNetwork."""

        node_ip = local_k8s_node().get("address", "") or "127.0.0.1"
        if port_is_listening(INGRESS_HTTP_PORT, node_ip) or port_is_listening(
            INGRESS_HTTP_PORT, "127.0.0.1"
        ):
            return f"{INGRESS_HTTP_PORT} 已监听"
        upstream = self._ingress_http_upstream()
        if not upstream:
            if not port_is_listening(E2B_EDGE_PROXY_PORT, "127.0.0.1"):
                raise CliError(f"Edge 代理 {E2B_EDGE_PROXY_PORT} 未监听，无法搭建 80 入口")
            upstream = f"127.0.0.1:{E2B_EDGE_PROXY_PORT}"
        nginx = shutil.which("nginx")
        if not nginx:
            return self._socat_edge_http_entry(node_ip, upstream)

        E2B_EDGE_HTTP_ENTRY_DIR.mkdir(parents=True, exist_ok=True)
        conf = f"""
worker_processes 2;
error_log {E2B_EDGE_HTTP_ENTRY_DIR / "error.log"} warn;
pid {E2B_EDGE_HTTP_ENTRY_PID};
events {{ worker_connections 1024; }}
http {{
  access_log {E2B_EDGE_HTTP_ENTRY_DIR / "access.log"};
  map $http_upgrade $connection_upgrade {{
    default upgrade;
    '' close;
  }}
  server {{
    listen {INGRESS_HTTP_PORT} default_server;
    listen [::]:{INGRESS_HTTP_PORT} default_server;
    location / {{
      proxy_http_version 1.1;
      proxy_set_header Host $host;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Proto $scheme;
      proxy_set_header Upgrade $http_upgrade;
      proxy_set_header Connection $connection_upgrade;
      proxy_pass http://{upstream};
    }}
  }}
}}
""".lstrip()
        E2B_EDGE_HTTP_ENTRY_CONF.write_text(conf, encoding="utf-8")
        if E2B_EDGE_HTTP_ENTRY_PID.is_file():
            self.runner.run(
                [nginx, "-p", str(E2B_EDGE_HTTP_ENTRY_DIR), "-c", str(E2B_EDGE_HTTP_ENTRY_CONF), "-s", "stop"],
                timeout=20,
                check=False,
            )
        self.runner.run(
            [nginx, "-p", str(E2B_EDGE_HTTP_ENTRY_DIR), "-c", str(E2B_EDGE_HTTP_ENTRY_CONF)],
            timeout=20,
        )
        if not (
            port_is_listening(INGRESS_HTTP_PORT, node_ip)
            or port_is_listening(INGRESS_HTTP_PORT, "127.0.0.1")
        ):
            raise CliError("已启动 edge-http-entry，但宿主 80 仍未监听")
        return f"{INGRESS_HTTP_PORT} → {upstream}"

    def ensure_local_e2b_dns(self) -> str:
        """Point test.e2b.app at the local node IP to avoid public DNS resolution."""

        node_ip = local_k8s_node().get("address", "") or "127.0.0.1"
        hosts = E2B_HOSTS_FILE
        try:
            lines = hosts.read_text(encoding="utf-8").splitlines()
        except OSError as exc:
            raise CliError(f"无法读取 {hosts}: {exc}") from exc
        marker = "kasandbox-e2b-domain"
        kept = [line for line in lines if marker not in line]
        kept.append(f"{node_ip} test.e2b.app  # {marker}")
        hosts.write_text("\n".join(kept) + "\n", encoding="utf-8")
        return f"test.e2b.app → {node_ip}"

    def configure_domain(self) -> list[tuple[str, str]]:
        """Configure ``*.e2b.app``: official script, local DNS, and an edge entry if 80 is not ready."""

        script = E2B_DIR / "k8s-deploy.sh"
        if not script.is_file():
            raise CliError(f"缺少域名配置脚本: {script}")
        # Forward host 80 to the ingress ClusterIP with hostNetwork=false, avoiding admission :8443.
        if self._ingress_ready():
            self._disable_ingress_host_network()
        ingress_entry = self._existing_ingress_domain_entry()
        if ingress_entry:
            status = self._domain_status(ingress_entry)
            if not all(status.values()):
                self._run_configure_domain(script)
                status = self._domain_status(ingress_entry)
            dns_note = f"*.e2b.app → {ingress_entry}，复用现有 DNS"
            entry_note = f"{ingress_entry}:80，ingress-nginx"
        else:
            dnsmasq_note = self.ensure_dnsmasq_registration()
            self._run_configure_domain(script)
            dns_note = f"{self.ensure_local_e2b_dns()}，dnsmasq：{dnsmasq_note}"
            entry_note = self.ensure_edge_http_entry()
            self.ensure_host_resolver()
            status = self._domain_status()

        if not all(status.values()):
            missing = [name for name, ok in status.items() if not ok]
            raise CliError(f"域名链路未就绪: {', '.join(missing)}（见 doc §6.5）")
        return [
            ("Ingress", "wildcard-e2b-app"),
            ("CoreDNS", "*.e2b.app → edge-api"),
            ("本机解析", dns_note),
            ("入口端口", entry_note),
        ]

    def _run_configure_domain(self, script: Path) -> None:
        """Run k8s-deploy.sh configure-domain; add repair hints on failure."""

        result = self.runner.run(
            ["bash", str(script), "configure-domain"],
            cwd=E2B_DIR,
            timeout=900,
            check=False,
        )
        if result.returncode == 0:
            return

        output_text = result.stdout or ""
        if (
            "validate.nginx.ingress.kubernetes.io" in output_text
            and "context deadline exceeded" in output_text
        ):
            raise CliError(output_text.rstrip() + "\n\n" + _WEBHOOK_TIMEOUT_HINT)
        raise CliError(f"命令失败({result.returncode}): bash {script} configure-domain")


    def _existing_ingress_domain_entry(self) -> str:
        """Check local wildcard resolution and E2B Edge reachability through Ingress."""
        cluster_ip = output([
            "kubectl", "-n", "ingress-nginx", "get", "service", "ingress-nginx-controller",
            "--ignore-not-found", "-o", "jsonpath={.spec.clusterIP}",
        ], timeout=10)
        try:
            address = str(ipaddress.IPv4Address(cluster_ip))
        except ValueError:
            return ""

        sandbox_id = "kasandboxdomainprobe"
        hostname = f"12345-{sandbox_id}.e2b.app"
        resolved = output(["getent", "ahostsv4", hostname], timeout=8)
        if {line.split()[0] for line in resolved.splitlines() if line.strip()} != {address}:
            return ""

        response = output([
            "curl", "-sS", "--noproxy", "*", "--max-time", "5",
            "--resolve", f"{hostname}:80:{address}", "--write-out", "\n%{http_code}",
            f"http://{hostname}/",
        ], timeout=7)
        body, _, status = response.rpartition("\n")
        if status not in {"404", "502"}:
            return ""
        try:
            payload = json.loads(body)
        except json.JSONDecodeError:
            return ""
        # Probe routing with a nonexistent Sandbox, without creating one.
        return address if isinstance(payload, dict) and payload.get("sandboxId") == sandbox_id else ""

    def _domain_status(self, ingress_entry: str = "") -> dict[str, bool]:
        """Check wildcard Ingress, CoreDNS rewrite, local resolution and entry port."""

        ingress = output(["kubectl", "get", "ingress", "-n", "e2b", "-o", "name"], timeout=15)
        coredns = output(
            ["kubectl", "get", "configmap", "coredns", "-n", "kube-system", "-o", "yaml"],
            timeout=15,
        )
        resolved = entry80 = bool(ingress_entry)
        if not ingress_entry:
            node_ip = local_k8s_node().get("address", "") or "127.0.0.1"
            resolved_raw = output(["getent", "hosts", "49983-kasandboxdomainprobe.e2b.app"], timeout=10)
            resolved = resolved_raw.split()[:1] in ([node_ip], ["127.0.0.1"])
            # Check on the node InternalIP: some environments reject loopback by policy.
            entry80 = port_is_listening(INGRESS_HTTP_PORT, node_ip) or port_is_listening(
                INGRESS_HTTP_PORT, "127.0.0.1"
            )
            if not (resolved and entry80) and self._existing_ingress_domain_entry():
                resolved = entry80 = True
        # Corefile regexes escape dots, so strip backslashes before searching for "e2b.app".
        unescaped = coredns.replace("\\", "")
        return {
            "wildcard Ingress": "wildcard" in ingress,
            "CoreDNS 重写": "e2b.app" in unescaped,
            "本机解析": resolved,
            "入口 80 端口": entry80,
        }

    def adopt_helm_owned_resources(
        self,
        release: str,
        namespace: str,
        name_tokens: tuple[str, ...],
    ) -> None:
        """Add Helm release metadata to existing objects that lack it."""

        kinds = (
            "serviceaccount",
            "service",
            "deployment",
            "secret",
            "configmap",
            "role",
            "rolebinding",
        )
        cluster_kinds = (
            "clusterrole",
            "clusterrolebinding",
            "validatingwebhookconfiguration",
            "mutatingwebhookconfiguration",
        )
        for kind in kinds:
            payload = k8s_json(["get", kind, "-n", namespace])
            for item in payload.get("items", []) or []:
                name = str(item.get("metadata", {}).get("name", ""))
                if not name or not any(token in name for token in name_tokens):
                    continue
                labels = item.get("metadata", {}).get("labels") or {}
                if (
                    labels.get("app.kubernetes.io/managed-by") == "Helm"
                    or item["metadata"].get("annotations", {}).get("meta.helm.sh/release-name")
                ):
                    continue
                print(f"收编到 Helm 发布 {release}：{kind}/{name}")
                self.runner.run(
                    [
                        "kubectl",
                        "annotate",
                        kind,
                        name,
                        "-n",
                        namespace,
                        f"meta.helm.sh/release-name={release}",
                        f"meta.helm.sh/release-namespace={namespace}",
                        "--overwrite",
                    ],
                    timeout=30,
                )
                self.runner.run(
                    [
                        "kubectl",
                        "label",
                        kind,
                        name,
                        "-n",
                        namespace,
                        "app.kubernetes.io/managed-by=Helm",
                        "--overwrite",
                    ],
                    timeout=30,
                )
        for kind in cluster_kinds:
            payload = k8s_json(["get", kind])
            for item in payload.get("items", []) or []:
                name = str(item.get("metadata", {}).get("name", ""))
                if not name or "e2b" not in name or "agentenv" in name:
                    continue
                if not any(token in name for token in name_tokens):
                    continue
                labels = item.get("metadata", {}).get("labels") or {}
                if labels.get("app.kubernetes.io/managed-by") == "Helm":
                    continue
                print(f"收编到 Helm 发布 {release}：{kind}/{name}")
                self.runner.run(
                    [
                        "kubectl",
                        "annotate",
                        kind,
                        name,
                        f"meta.helm.sh/release-name={release}",
                        f"meta.helm.sh/release-namespace={namespace}",
                        "--overwrite",
                    ],
                    timeout=30,
                )
                self.runner.run(
                    [
                        "kubectl",
                        "label",
                        kind,
                        name,
                        "app.kubernetes.io/managed-by=Helm",
                        "--overwrite",
                    ],
                    timeout=30,
                )

    def patch_recreate(self, deployment: str) -> None:
        # hostNetwork services hold fixed host ports; RollingUpdate keeps the old Pod first,
        # so the new Pod cannot bind.
        current = k8s_json(["get", "deployment", deployment, "-n", "e2b"])
        strategy = current.get("spec", {}).get("strategy", {}).get("type", "RollingUpdate")
        unavailable = int(current.get("status", {}).get("unavailableReplicas", 0) or 0)
        revision_text = (
            current.get("metadata", {})
            .get("annotations", {})
            .get("deployment.kubernetes.io/revision", "1")
        )
        try:
            revision = int(revision_text)
        except (TypeError, ValueError):
            revision = 1
        if strategy != "Recreate" and unavailable and revision > 1:
            self.runner.run(
                ["kubectl", "rollout", "undo", f"deployment/{deployment}", "-n", "e2b"],
                timeout=180,
            )
        self.runner.run(
            [
                "kubectl",
                "patch",
                f"deployment/{deployment}",
                "-n",
                "e2b",
                "--type=merge",
                "-p",
                '{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}',
            ],
            timeout=60,
        )

    def e2b_pods(self) -> list[dict[str, object]]:
        payload = k8s_json(["get", "pods", "-n", "e2b"])
        result: list[dict[str, object]] = []
        for item in payload.get("items", []):
            metadata = item.get("metadata", {})
            status = item.get("status", {})
            statuses = status.get("containerStatuses", []) or []
            init_statuses = status.get("initContainerStatuses", []) or []
            init_ok = all(
                container.get("state", {}).get("terminated", {}).get("exitCode") == 0
                for container in init_statuses
            )
            ready = (
                status.get("phase") == "Running"
                and bool(statuses)
                and all(bool(container.get("ready")) for container in statuses)
                and init_ok
                and not metadata.get("deletionTimestamp")
            )
            result.append(
                {
                    "name": metadata.get("name", "unknown"),
                    "phase": status.get("phase", "Unknown"),
                    "ready": ready,
                }
            )
        return result

    def _kernel_paths(self) -> list[Path]:
        """Return Firecracker kernel paths declared by the current bundle."""

        compat = load_bundle_compat(self.bundle)
        found: list[Path] = []
        for pattern in compat.e2b_kernel_globs:
            found.extend(Path(match) for match in sorted(glob(pattern)))
        # Keep stable order and dedupe; glob only returns existing paths, but still check is_file.
        return [path for path in dict.fromkeys(found) if path.is_file()]

    def verify_e2b_install(self) -> list[tuple[str, str]]:
        """Verify the E2B control plane; does not create a sandbox or verify envd access."""
        installed = rpm_query("e2b-infra")
        if installed == "missing":
            raise CliError("e2b-infra 未安装")
        if output(["systemctl", "is-active", "e2b-orchestrator"]) != "active":
            raise CliError("e2b-orchestrator 未运行")
        if not wait_for_port(5008, timeout=15):
            raise CliError("Orchestrator gRPC 端口 5008 未监听")

        for port, label in ((E2B_API_PORT, "API"), (E2B_EDGE_HEALTH_PORT, "Edge health")):
            result = run(["curl", "-fsS", "--max-time", "10", f"http://127.0.0.1:{port}/health"], timeout=12)
            if result.returncode != 0:
                raise CliError(f"{label} 健康检查失败: {result.stdout.strip()}")

        release = output(["helm", "status", "e2b-api", "-n", "e2b", "-o", "json"], timeout=15)
        if not release:
            raise CliError("未找到 Helm 发布 e2b-api")
        try:
            release_data = json.loads(release)
        except json.JSONDecodeError as exc:
            raise CliError("Helm 发布状态无法解析") from exc
        if release_data.get("info", {}).get("status") != "deployed":
            raise CliError(f"Helm 发布状态异常：{release_data.get('info', {}).get('status')}")

        pods = self.e2b_pods()
        if not pods:
            raise CliError("e2b 命名空间没有 Pod")
        not_ready = [str(pod["name"]) for pod in pods if not pod["ready"]]
        if not_ready:
            raise CliError(f"E2B Pod 未就绪：{', '.join(not_ready)}")

        node = local_k8s_node()
        if node.get("ready") != "Ready":
            raise CliError("Kubernetes 节点安装后未就绪")
        for path in (
            E2B_DIR / "bin" / "firecracker",
            E2B_DIR / "bin" / "vmlinux.bin",
            FC_ENVD_DIR / "envd",
        ):
            if not path.is_file():
                raise CliError(f"缺少 Firecracker 运行资产: {path}")
        kernels = self._kernel_paths()
        if not kernels:
            compat = load_bundle_compat(self.bundle)
            raise CliError(
                "缺少 Firecracker 内核: 未找到匹配 "
                f"{', '.join(compat.e2b_kernel_globs)} 的 vmlinux.bin"
            )
        if (
            not SNAPSHOT_CACHE_DIR.is_dir()
            or run(
                ["mountpoint", "-q", str(SNAPSHOT_CACHE_DIR)], timeout=10
            ).returncode
            != 0
        ):
            raise CliError(
                f"缺少模板构建缓存挂载: {SNAPSHOT_CACHE_DIR}（需要 tmpfs）"
            )
        return [
            ("KASandbox", rpm_query("KASandbox")),
            ("E2B Runtime", installed),
            ("Orchestrator", "运行中，gRPC 5008 正常"),
            ("API / Edge", "HTTP 200"),
            ("E2B Pod", f"{len(pods)}/{len(pods)} 已就绪"),
            ("Kubernetes", f"{node['name']} 已就绪"),
        ]


class E2BProduct:
    spec = ProductSpec(
        id="e2b",
        label="E2B Runtime",
        package="e2b-infra",
        description="E2B API, Orchestrator and sandbox runtime binaries.",
    )
    scope = frozenset({"e2b"})

    def is_installed(self) -> bool:
        return rpm_query(self.spec.package) != "missing"

    def optional_components(self) -> tuple[OptionalComponent, ...]:
        return OPTIONAL_COMPONENTS

    def install_steps(self) -> list[tuple[str, str]]:
        return list(INSTALL_STEPS)

    def install(self, request: InstallRequest) -> None:
        run_obj = E2BInstallRun(request, scope=self.scope)
        run_steps(
            request,
            ("e2b",),
            run_obj.steps(),
            command_runner=run_obj.runner,
        )
        finish_install(self.spec.label, indent=2)

    def uninstall_targets(self) -> tuple[str, ...]:
        """RPMs removed on uninstall (shown on the confirmation page)."""

        return ("e2b-infra",)

    def uninstall(self, request: UninstallRequest) -> None:
        UninstallFlow(
            request,
            UninstallPlan(
                label=self.spec.label,
                scope=self.scope,
                remove_rpms=("e2b-infra",),
                expect_present=("KASandbox",),
            ),
        ).execute()
