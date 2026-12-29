"""Install AgentENV CRI offline on an existing Kubernetes node."""

from __future__ import annotations

import datetime as dt
import hashlib
import json
import os
import re
import shutil
import socket
import sys
import tarfile
import tempfile
import time
from contextlib import ExitStack, contextmanager
from dataclasses import asdict, dataclass, replace
from importlib.util import find_spec
from pathlib import Path
from urllib.parse import urlsplit

import tomllib

from ..core.bundle import repo_rpms
from ..core.bundle_compat import (
    bundle_compat_for,
    cri_version_compatible,
    kasandbox_version_allowed,
    load_bundle_compat,
)
from ..core.env import (
    output,
    directory_size_mb,
    local_addresses,
    os_release,
    platform_machine,
    rpm_query,
)
from ..core.errors import CliError
from ..core.exec import run
from ..core.paths import backup_root, state_dir
from ..engine.harbor_registry import load_harbor_endpoint
from ..engine.runner import Step, StepRunner
from ..style import accent, kv_line, section_rule, terminal_width, warning
from . import agentenv_cluster as cluster
from . import agentenv_host as host
from .agentenv_support import ChangeLedger
from .base import (
    InstallRequest,
    InstallRunBase,
    ProductSpec,
    UninstallRequest,
    finish_install,
)

STEPS = (
    ("agentenv_bootstrap", "离线准备节点工具"),
    ("agentenv_bundle", "校验 AgentENV 离线包与目标节点"),
    ("agentenv_packages", "安装本地 RPM 和依赖"),
    ("agentenv_native", "准备原生 AgentENV"),
    ("agentenv_runtime", "激活 AgentENV CRI Runtime"),
    ("agentenv_image", "准备模板底包"),
    ("agentenv_template", "准备并查询验收模板"),
    ("agentenv_mux", "接入 cri-multiplex 与 kubelet"),
    ("agentenv_admission", "配置 RuntimeClass 和统一 Webhook"),
    ("agentenv_verify", "验收模板 ID 和别名的 Pod 生命周期"),
)
UNINSTALL = (
    ("agentenv_restore", "回退 AgentENV 接入并停用 Runtime"),
    ("agentenv_remove", "移除 AgentENV CRI RPM"),
    ("agentenv_native_verify", "核验原生 AgentENV 与 Kubernetes"),
)
#: Firecracker warm-pool processes are not Sandboxes (hidden from ``aenv list``)
#: but trip the deactivate pgrep check.
FIRECRACKER_PATTERN = "^/var/lib/aenv/deps/firecracker/"
POOL_DRAIN_TIMEOUT = 120
POOL_DRAIN_INTERVAL = 5

DNS_NAME = re.compile(r"[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?")
IMAGE = re.compile(
    r"[A-Za-z0-9.-]+(?::[0-9]+)?/[A-Za-z0-9._:/-]+(?:@sha256:[a-f0-9]{64})?"
)


def normalize_image_config(config: Config, path: Path | None) -> tuple[Config, str]:
    """Rewrite the template image host to one in the Harbor certificate SAN and save it."""

    image = config.image
    registry_host, _, port = image.split("/", 1)[0].partition(":")
    port = port or "443"
    valid = host.certificate_hosts(registry_host, port)
    if not valid or registry_host in valid:
        return config, ""

    local = [
        address
        for address in local_addresses()
        if address in valid and address not in ("127.0.0.1", "::1")
    ]
    remote = sorted(
        item for item in valid if item not in ("127.0.0.1", "::1", "localhost")
    )
    candidates = local or remote
    if not candidates:
        raise CliError(
            f"模板镜像的仓库地址 {registry_host}:{port} 不在 Harbor 证书 SAN 内，"
            f"证书里也没有可用地址（{', '.join(sorted(valid))}）"
        )
    chosen = candidates[0]
    fixed = f"{chosen}:{port}/" + image.split("/", 1)[1]
    note = f"模板镜像地址已按证书 SAN 校正：{registry_host}:{port} → {chosen}:{port}"

    if path is not None and rewrite_config_image(path, fixed):
        note += f"，已写回 {Path(path)}"
    return replace(config, image=fixed), note


def bundled_template_image(bundle: Path | None = None) -> str:
    """Return the Harbor image reference for the bundle's base image."""

    try:
        endpoint = load_harbor_endpoint()
    except CliError:
        return ""
    compat = load_bundle_compat(bundle)
    return f"{endpoint.registry}/{compat.agentenv_template_image}"


def is_registry_image(image: str) -> bool:
    """Whether this is a full OCI reference with a registry address (short names time out offline)."""

    if not image or not IMAGE.fullmatch(image):
        return False
    hostname = image.split("/", 1)[0]
    return "." in hostname or ":" in hostname or hostname == "localhost"


def image_from_tar(tar: Path) -> str:
    """Read the single RepoTag from the manifest.json in a docker load archive."""

    try:
        with tarfile.open(tar, "r:*") as handle:
            payload = handle.extractfile("manifest.json")
            if payload is None:
                return ""
            manifest = json.load(payload)
        tags = [tag for item in manifest for tag in (item.get("RepoTags") or [])]
    except (OSError, tarfile.TarError, KeyError, TypeError, ValueError):
        return ""
    return tags[0] if len(tags) == 1 else ""


def local_harbor_host() -> str:
    """host[:port] of the local Harbor (from /opt/e2b-infra/.env); empty string if unavailable."""

    try:
        return load_harbor_endpoint().host
    except Exception:
        return ""


def _is_placeholder_host(host: str) -> bool:
    return host == "registry.example.com" or host.endswith(".example.com")


def align_template_image(configured: str, actual: str, local_host: str = "") -> str:
    """Use the tar's repo:tag with the config's registry; placeholders map to local Harbor."""

    if not actual or not is_registry_image(actual) or "/" not in configured:
        return configured
    host_part = configured.split("/", 1)[0]
    actual_host, _, actual_rest = actual.partition("/")
    if not host_part or not actual_rest:
        return configured
    if local_host and (host_part != local_host):
        # Use the local Harbor when the configured registry is a placeholder or unreachable.
        host_part = local_host
    if actual_host == host_part:
        return actual
    return f"{host_part}/{actual_rest}"


def rewrite_config_image(path: Path | None, image: str) -> bool:
    """Write image back to agentenv.toml (keeping .bak); return whether anything changed."""

    if path is None:
        return False
    target = Path(path)
    if not target.is_file():
        return False
    text = target.read_text(encoding="utf-8")
    updated = re.sub(r"^image\s*=.*$", f'image = "{image}"', text, count=1, flags=re.M)
    if updated == text:
        return False
    target.with_suffix(".toml.bak").write_text(text, encoding="utf-8")
    target.write_text(updated, encoding="utf-8")
    return True

NATIVE_DEPENDENCIES = {
    "iproute": ("ip",),
    "iptables": ("iptables-restore", "iptables-save"),
    "e2fsprogs": ("debugfs", "mkfs.ext4", "resize2fs"),
    "sudo": ("sudo",),
    "umoci": ("umoci",),
    "zstd": ("zstd",),
}
BOOTSTRAP_RPMS = {
    "curl": ("curl",),
    "jq": ("jq",),
    "iproute": ("ip", "ss"),
    "kmod": ("modinfo", "modprobe"),
    "openssl": ("openssl",),
}
BUNDLE_TOOLS = ("kubectl", "crictl", "helm", "ctr")


def check_platform() -> None:
    os_id = os_release().get("ID", "")
    architecture = platform_machine()
    if os_id.lower() != "openeuler" or architecture != "aarch64":
        raise CliError(
            "AgentENV 离线部署首版支持 openEuler aarch64"
            f"（检测到 ID={os_id or '未知'}，架构={architecture}）"
        )


@dataclass(frozen=True)
class Config:
    node: str
    namespace: str
    template: str
    image: str
    api_url: str
    release: str
    context: str
    bind: str = "127.0.0.1:8000"
    api_key_file: str = ""

    @property
    def key_file(self) -> Path | None:
        return Path(self.api_key_file) if self.api_key_file else None

    @classmethod
    def load(cls, path: Path) -> Config:
        try:
            with path.open("rb") as handle:
                fields = tomllib.load(handle)
            config = cls(**fields)
            config.validate()
            return config
        except (OSError, TypeError, ValueError) as exc:
            raise CliError(f"AgentENV 部署配置无效: {path}。{exc}") from exc

    def validate(self) -> None:
        if not all(isinstance(value, str) for value in asdict(self).values()):
            raise ValueError("配置值必须为字符串")
        for name in (self.node, self.namespace, self.template, self.release):
            if not DNS_NAME.fullmatch(name) or len(name) > 253:
                raise ValueError("节点、命名空间、模板与 release 必须使用合法名称")
        if not self.context or self.context.startswith("-"):
            raise ValueError("必须指定 Kubernetes context")
        if not is_registry_image(self.image):
            raise ValueError(
                "必须指定带内网仓库地址的完整 OCI 引用"
                "（如 <Harbor>:30443/e2b-orchestration/openeuler:24.03-custom）"
            )
        parsed = urlsplit(self.api_url)
        if (
            parsed.scheme not in ("http", "https")
            or not parsed.hostname
            or parsed.username
            or parsed.password
            or parsed.query
            or parsed.fragment
            or parsed.path not in ("",)
            or any(c in self.api_url for c in ",{}\\")
        ):
            raise ValueError(
                "api_url 必须是统一 Webhook 可访问的 HTTP(S) 地址，结尾无需斜杠"
            )
        if parsed.port == 0:
            raise ValueError("api_url 的端口必须大于 0")
        if self.bind not in ("127.0.0.1:8000", "0.0.0.0:8000"):
            raise ValueError("bind 必须为 127.0.0.1:8000 或 0.0.0.0:8000")
        if self.key_file is not None and not self.key_file.is_absolute():
            raise ValueError("api_key_file 必须为绝对路径")


def sha256(path: Path) -> str:
    with path.open("rb") as handle:
        return hashlib.file_digest(handle, "sha256").hexdigest()


def verified_bundle(bundle: Path) -> str:
    compat = load_bundle_compat(bundle)
    manifest = bundle / "SHA256SUMS"
    if manifest.is_symlink() or not manifest.is_file():
        raise CliError("离线包缺少 SHA256SUMS")
    payload = manifest.read_bytes()
    checked = set()
    for line in payload.decode("utf-8").splitlines():
        match = re.fullmatch(r"([a-fA-F0-9]{64}) [ *](.+)", line)
        if not match:
            raise CliError("SHA256SUMS 格式错误")
        name = Path(match[2].removeprefix("./"))
        path = bundle / name
        if (
            name.is_absolute()
            or ".." in name.parts
            or path.resolve() != path
            or path in checked
            or not path.is_file()
            or sha256(path) != match[1].lower()
        ):
            raise CliError(f"离线包校验失败: {name}")
        checked.add(path)
    required = {bundle / "repo/repodata/repomd.xml", bundle / "helm/Chart.yaml"}
    required.update(bundle / "native" / name for name in compat.agentenv_native_assets)
    compat_path = bundle / "metadata" / "compat.json"
    if compat_path.is_file():
        required.add(compat_path)
    for directory in ("repo", "helm", "native", "wheels", "images", "tools"):
        if (bundle / directory).is_symlink():
            raise CliError(f"离线包目录中含符号链接: {directory}")
        for path in (bundle / directory).rglob("*"):
            if path.is_symlink():
                raise CliError(f"离线包目录中含符号链接: {path}")
            if path.is_file():
                required.add(path)
    if absent := required - checked:
        raise CliError(f"离线包缺少制品或校验项: {min(absent).relative_to(bundle)}")
    return hashlib.sha256(payload).hexdigest()


@contextmanager
def installer_lock():
    import fcntl

    directory = state_dir()
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (directory / "agentenv.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise CliError("另一项 AgentENV 部署操作正在运行") from exc
        yield


class AgentEnvRun(InstallRunBase):
    def __init__(self, request: InstallRequest, config: Config):
        super().__init__(request, scope=frozenset({"agentenv"}))
        self.config = config
        self.record = self.state.product("agentenv")
        self.changes = self.record.setdefault("changes", {})
        self.ledger = ChangeLedger(self.changes, self.save)
        self.packages: dict[str, tuple[Path, str]] = {}
        self.template_id = ""
        self.bundle_fingerprint = ""
        self.compat = load_bundle_compat(self.bundle)
        self.host = host.AgentEnvHost(
            ledger=self.ledger,
            runner=self.runner,
            config=self.config,
            bundle=self.bundle,
            record=self.record,
            state=self.state,
            command=self.command,
            compat=self.compat,
        )
        self.cluster = cluster.AgentEnvCluster(
            ledger=self.ledger,
            runner=self.runner,
            config=self.config,
            command=self.command,
            bundle=self.bundle,
            record=self.record,
            host=self.host,
            compat=self.compat,
        )

    def bundle_checksum(self) -> str:
        if not self.bundle_fingerprint:
            self.bundle_fingerprint = verified_bundle(self.bundle)
        return self.bundle_fingerprint

    @contextmanager
    def offline_tools(self):
        tools = self.bundle / "tools"
        missing = [
            name
            for name in BUNDLE_TOOLS
            if not shutil.which(name) and (tools / name).is_file()
        ]
        if not missing:
            yield
            return
        check_platform()
        self.bundle_checksum()
        with tempfile.TemporaryDirectory(prefix="kasandbox-agentenv-tools-") as stage:
            for name in missing:
                executable = Path(stage) / name
                shutil.copyfile(tools / name, executable)
                executable.chmod(0o755)
            original_path = os.environ.get("PATH")
            os.environ["PATH"] = os.pathsep.join(filter(None, (original_path, stage)))
            try:
                yield
            finally:
                if original_path is None:
                    os.environ.pop("PATH", None)
                else:
                    os.environ["PATH"] = original_path

    def bootstrap(self) -> list[tuple[str, str]]:
        check_platform()
        for command in ("dnf", "rpm", "systemctl"):
            if not shutil.which(command):
                raise CliError(f"缺少节点前置命令: {command}")
        self.bundle_checksum()
        missing = [
            package
            for package, commands in BOOTSTRAP_RPMS.items()
            if any(not shutil.which(command) for command in commands)
        ]
        if missing:
            self.dnf_local(["install", *missing])
        return [("节点工具 RPM", "、".join(missing) or "已就绪")]

    def command(
        self, args: list[str], *, timeout: int = 60, expected: str | None = None
    ) -> str:
        result = self.runner.text(args, timeout=timeout)
        if expected is not None and result != expected:
            raise CliError(f"命令返回值不符合预期: {args[0]}，预期 {expected}")
        return result

    def save(self) -> None:
        self.state.save()

    def remember(self, name: str, value) -> None:
        self.ledger.remember(name, value)

    def forget(self, name: str) -> None:
        self.ledger.forget(name)

    # -- Change ledger rebuild -------------------------------------------------------
    def _baseline(self) -> dict:
        """Read the pre-install baseline snapshot."""

        directory = str(self.record.get("backup_dir") or "").strip()
        if not directory:
            return {}
        try:
            payload = (Path(directory) / "baseline.json").read_text(encoding="utf-8")
            data = json.loads(payload)
        except (OSError, ValueError):
            return {}
        return data if isinstance(data, dict) else {}

    def _owned_config_files(self, endpoint: str) -> dict[str, str]:
        """Config files generated by this tool; shared units are never touched."""

        files: dict[str, str] = {}
        try:
            override = host.KUBELET_OVERRIDE.read_bytes()
            dropin = host.KUBELET_DROPIN.read_bytes()
        except OSError:
            override = dropin = b""
        text = override.decode("utf-8", "replace")
        if (
            endpoint
            and text.startswith('KUBELET_KUBEADM_ARGS="')
            and f"--container-runtime-endpoint={endpoint}" in text
            and dropin.decode("utf-8", "replace")
            == f"[Service]\nEnvironmentFile={host.KUBELET_OVERRIDE}\n"
        ):
            files[str(host.KUBELET_OVERRIDE)] = host.encode(override)
            files[str(host.KUBELET_DROPIN)] = host.encode(dropin)
        try:
            mux_dropin = host.MUX_DROPIN.read_bytes()
        except OSError:
            mux_dropin = b""
        if "agentenv-enabled=true" in mux_dropin.decode("utf-8", "replace"):
            files[str(host.MUX_DROPIN)] = host.encode(mux_dropin)
        return files

    def _mux_state(self) -> str:
        try:
            args = self.host.service_args("cri-multiplex")
        except (CliError, OSError):
            return ""
        for index, arg in enumerate(args):
            for flag in ("--state-dir", "-state-dir"):
                if arg == flag and index + 1 < len(args):
                    return str(Path(args[index + 1]) / "state.json")
                if arg.startswith(flag + "="):
                    return str(Path(arg.split("=", 1)[1]) / "state.json")
        return str(Path(host.STATE_DIR) / "state.json")

    def _release_owner(self) -> str:
        try:
            values = self.cluster.command(
                self.cluster.helm("get", "values", self.config.release, "-o", "json"),
                timeout=60,
            )
            data = json.loads(values or "{}")
        except (CliError, ValueError, OSError):
            return ""
        return str((data or {}).get("installerOwner") or "")

    def _exists(self, kind: str, name: str) -> bool:
        try:
            return bool(self.cluster.get(kind, name))
        except (CliError, ValueError, OSError):
            return False

    def rebuild_changes(self) -> list[tuple[str, str]]:
        """Rebuild the rollback ledger from the baseline backup and live state (confirmed traces only)."""

        notes: list[tuple[str, str]] = []
        baseline = self._baseline()
        installed = rpm_query("agentenv")
        if installed != "missing" and installed == self.record.get("package"):
            self.changes["rpm_added"] = True
            notes.append(("AgentENV RPM", f"{installed}，卸载时移除"))
        endpoint = ""
        try:
            endpoint = self.host.check_kubelet()
        except (CliError, OSError):
            endpoint = ""
        files = self._owned_config_files(endpoint)
        if files:
            self.changes["files"] = files
            notes.append(
                ("配置文件", "、".join(Path(name).name for name in files))
            )
        previous = str(baseline.get("kubelet_endpoint") or "")
        if files and previous and previous != endpoint:
            self.changes["previous_endpoint"] = previous
            notes.append(("kubelet CRI", f"{endpoint or '?'} → {previous}"))
        if endpoint:
            self.changes["mux_endpoint"] = endpoint
            self.changes["mux_state"] = self._mux_state()
        if installed != "missing":
            try:
                if self.command([host.CONTROL, "status"]) != "native":
                    self.changes["runtime_activation"] = True
                    notes.append(("运行时", "AgentENV CRI → native，先停投再移除"))
            except (CliError, OSError):
                pass
        try:
            release = self.cluster.webhook_release()
        except (CliError, ValueError, OSError):
            release = {}
        revision = baseline.get("helm_revision")
        if release and isinstance(revision, int):
            self.changes["helm_revision"] = revision
            notes.append(("Webhook Helm 发布", f"{self.config.release} 回退到 r{revision}"))
        elif release and int(release.get("revision") or 0) == 1:
            owner = self._release_owner()
            if owner:
                self.changes["helm_created"] = owner
                notes.append(
                    ("Webhook Helm 发布", f"{self.config.release}，本工具创建，删除")
                )
        if self.config.namespace and self._exists("namespace", self.config.namespace):
            self.changes["namespace_created"] = self.config.namespace
            notes.append(("验收命名空间", self.config.namespace))
        if not self.changes:
            return []
        self.save()
        notes.append(("未纳入", "RuntimeClass / 节点标签 / 共享 cri-multiplex unit 保持不动"))
        return notes

    def _check_host_prerequisites(self) -> set[str]:
        check_platform()
        for command in (
            "dnf", "rpm", "systemctl", "kubectl", "crictl", "helm",
            "modinfo", "modprobe", "curl", "jq", "ss", "runuser",
            "install", "getent", "chown",
        ):
            if not shutil.which(command):
                raise CliError(f"缺少节点前置命令: {command}")
        if (
            find_spec("e2b") is None
            and not (self.bundle / "wheels/requirements.txt").is_file()
        ):
            raise CliError(
                "验收需要 E2B SDK，请准备 wheels/requirements.txt 和完整 wheelhouse"
            )
        if (
            self.request.strict_disk
            and shutil.disk_usage("/").free
            < directory_size_mb(self.bundle) * 2 * 1024**2
        ):
            raise CliError("根分区剩余空间不足离线包大小的两倍")
        current_addresses = local_addresses()
        target = self.cluster.get("node", self.config.node)
        node_addresses = {
            a["address"]
            for a in target.get("status", {}).get("addresses", [])
            if a.get("type") == "InternalIP"
        }
        if self.config.node != socket.gethostname() and not (
            node_addresses & current_addresses
        ):
            raise CliError("目标 Kubernetes 节点与当前宿主机不匹配")
        return current_addresses

    def _check_bundle_packages(self) -> str:
        fingerprint = self.bundle_checksum()
        if (
            (self.bundle / bundle_compat_for(self).agentenv_webhook_image_tar).is_file()
            and not shutil.which("ctr")
        ):
            raise CliError("导入离线 Webhook 镜像需要节点上的 ctr 命令")
        for name in ("agentenv", "KASandbox"):
            matched = []
            for path in repo_rpms(self.repo, name):
                fields = self.command(
                    [
                        "rpm", "-qp", "--qf",
                        "%{NAME}|%{VERSION}-%{RELEASE}.%{ARCH}", str(path),
                    ]
                )
                rpm_name, _, version = fields.partition("|")
                if rpm_name == name and version.endswith(".aarch64"):
                    matched.append((path, f"{name}-{version}"))
            if len(matched) != 1:
                raise CliError(f"离线包需要唯一匹配架构的 {name} RPM")
            self.packages[name] = matched[0]
        if rpm_query("agentenv-cri-runtime") not in (
            "missing",
            self.packages["agentenv"][1],
        ):
            raise CliError("检测到旧版 agentenv-cri-runtime RPM，请先按使用指南迁移")
        installed = rpm_query("agentenv")
        if installed not in ("missing", self.packages["agentenv"][1]):
            raise CliError("检测到不同版本的 AgentENV RPM，请先按使用指南回退")
        if installed != "missing":
            active = self.command([host.CONTROL, "status"])
            if active != "native" and not self.changes.get("runtime_activation"):
                raise CliError("已有未由本工具管理的激活版本，请按使用指南停用后再接入")
        allowed_kasandbox = bundle_compat_for(self).kasandbox_compatible_versions
        installed_kasandbox = rpm_query("KASandbox")
        if not kasandbox_version_allowed(installed_kasandbox, allowed_kasandbox):
            raise CliError(
                f"当前 KASandbox ({installed_kasandbox}) 不在 AgentENV 兼容列表: "
                f"{', '.join(allowed_kasandbox)}"
            )
        if self.changes and self.record.get("bundle_sha256") not in (None, fingerprint):
            raise CliError("AgentENV 离线包与部署记录不同，请先按原配置回退")
        stored = self.record.get("config")
        if self.changes and stored is not None and stored != asdict(self.config):
            raise CliError("部署配置已变化，请先使用原配置卸载")
        return fingerprint

    def _remember_network_plan(self) -> None:
        self.host.preflight()
        network_plan = self.host.check_network(self.cluster.network_allocations())
        if not network_plan:
            return
        self.remember("agentenv_networks", network_plan)
        print(
            warning(
                "AgentENV 默认网段与现有网络重叠，将在「准备原生 AgentENV」时改用："
                f"{network_plan['host_interaction_cidr']} / {network_plan['veth_cidr']}"
            )
        )

    def _check_runtime_state(self, current_addresses: set[str]) -> None:
        self.check_helm_chart()
        if self.host.active("aenv"):
            self.require_no_sandbox()
            self.cluster.check_api_health()
        elif self.host.property("aenv", "LoadState") == "not-found":
            url = urlsplit(self.config.api_url)
            if (
                self.config.bind == "127.0.0.1:8000"
                and url.scheme == "http"
                and url.port == host.AGENTENV_HTTP_PORT
                and url.hostname in current_addresses
                and not cluster.api_is_loopback(self.config.api_url)
            ):
                raise CliError(
                    "api_url 指向节点 IP，但 bind 仅监听 127.0.0.1:8000。"
                    "同节点 Webhook 可使用 http://127.0.0.1:8000"
                )

    def preflight(self) -> list[tuple[str, str]]:
        current_addresses = self._check_host_prerequisites()
        fingerprint = self._check_bundle_packages()
        self._remember_network_plan()
        cluster_identity = self.cluster.preflight()
        self._check_runtime_state(current_addresses)
        self.record.update(
            bundle_sha256=fingerprint,
            config=asdict(self.config),
            package=self.packages["agentenv"][1],
            bundle=str(self.bundle),
        )
        self.changes["cluster_identity"] = cluster_identity
        self.save()
        return [("AgentENV", self.packages["agentenv"][1]), ("节点", self.config.node)]

    def check_helm_chart(self) -> None:
        chart = self.command(["helm", "show", "chart", str(self.bundle / "helm")])
        fields = dict(re.findall(r"^(name|version):\s*([^\r\n]+)", chart, re.MULTILINE))
        installed = self.cluster.webhook_release()
        if not installed and not shutil.which("openssl"):
            raise CliError("首次部署 AgentENV Webhook 需要 openssl 生成 TLS 证书")
        if (
            not fields.get("name")
            or not fields.get("version")
            or (
                installed
                and not self.changes.get("helm_created")
                and installed.get("chart") != f"{fields['name']}-{fields['version']}"
            )
        ):
            raise CliError(
                "离线 Helm chart 必须与已部署 release 的 chart 名称和版本一致"
            )

    def capture_baseline(self) -> None:
        """Write the pre-change baseline snapshot (first mutating step, not preflight)."""

        backup_dir = self.record.get("backup_dir")
        if not backup_dir or (Path(backup_dir) / "baseline.json").exists():
            return
        baseline = {}
        for unit in ("aenv", "cri-multiplex", "kubelet"):
            baseline[unit] = self.command(
                [
                    "systemctl",
                    "show",
                    unit,
                    "-p",
                    "FragmentPath",
                    "-p",
                    "DropInPaths",
                    "-p",
                    "ExecStart",
                    "-p",
                    "ActiveState",
                ]
            )
        baseline["kubelet_endpoint"] = self.host.check_kubelet()
        release = self.cluster.webhook_release()
        baseline["helm_revision"] = int(release["revision"]) if release else None
        baseline["packages"] = {name: rpm_query(name) for name in self.packages}
        host.atomic_write(
            Path(backup_dir) / "baseline.json",
            json.dumps(baseline, ensure_ascii=False, indent=2).encode(),
            0o600,
        )

    def install_packages(self) -> list[tuple[str, str]]:
        self.capture_baseline()
        args = [
            name
            for name, commands in NATIVE_DEPENDENCIES.items()
            if any(not shutil.which(command) for command in commands)
        ]
        if rpm_query("KASandbox") == "missing":
            if rpm_query("e2b-infra") != "missing":
                raise CliError(
                    "已有 e2b-infra；请由管理员先确认所需 KASandbox RPM 的兼容性"
                )
            args.append(str(self.packages["KASandbox"][0]))
        if rpm_query("agentenv") == "missing":
            self.remember("rpm_added", True)
            args.append(str(self.packages["agentenv"][0]))
        if args:
            self.dnf_local(["install", *args])
        if (
            rpm_query("agentenv") != self.packages["agentenv"][1]
            or rpm_query("KASandbox") == "missing"
        ):
            raise CliError("RPM 安装后版本校验失败")
        if find_spec("e2b") is None:
            wheels = self.bundle / "wheels"
            requirements = wheels / "requirements.txt"
            packages = requirements.read_text(encoding="utf-8").splitlines()
            if not packages or any(
                not re.fullmatch(r"[A-Za-z0-9_.-]+==[A-Za-z0-9_.+-]+", line)
                for line in packages
            ):
                raise CliError("离线 SDK 依赖清单须逐行固定版本，且只能引用本地 wheel")
            venv = Path(self.record["backup_dir"]) / "sdk"
            self.command([sys.executable, "-m", "venv", str(venv)], timeout=180)
            python = venv / "bin/python"
            self.command(
                [
                    str(python),
                    "-m",
                    "pip",
                    "--isolated",
                    "--disable-pip-version-check",
                    "install",
                    "--no-index",
                    "--find-links",
                    str(wheels),
                    "--only-binary=:all:",
                    "--no-deps",
                    "-r",
                    str(requirements),
                ],
                timeout=180,
            )
            self.command([str(python), "-m", "pip", "check"], timeout=60)
            self.command([str(python), "-c", "from e2b import Sandbox"], timeout=30)
            self.record["sdk_python"] = str(python)
        else:
            self.record["sdk_python"] = sys.executable
        self.save()
        return [
            ("AgentENV RPM", rpm_query("agentenv")),
            ("KASandbox RPM", rpm_query("KASandbox")),
        ]

    def native(self) -> list[tuple[str, str]]:
        applied = self.host.native(self.bundle)
        notes: list[tuple[str, str]] = [("原生 HTTP", "HTTP 204")]
        if applied:
            notes.insert(0, ("内部网段", applied))
        return notes

    def require_no_sandbox(self) -> None:
        self.cluster.require_drained()
        if self.host.active("aenv"):
            data = json.loads(
                self.host.with_credentials(["aenv", "list", "--output", "json"])
            )
            if not isinstance(data, list) or data:
                raise CliError("仍有 AgentENV Sandbox 或无法确认排空")

    def activate(self) -> list[tuple[str, str]]:
        self.require_no_sandbox()
        self.remember("runtime_activation", True)
        self.host.stop_runtime_service()
        self.host.with_credentials([host.CONTROL, "activate", "--drained"])
        # activate swaps the runtime but does not start aenv; start it and wait for the HTTP/socket.
        self.host.start_service(restart=True)
        version = self.command([host.CONTROL, "status"])
        prefix = bundle_compat_for(self).agentenv_cri_prefix
        if not cri_version_compatible(version, prefix):
            raise CliError(
                f"未激活兼容的 AgentENV CRI Runtime（期望前缀 {prefix}，实际 {version}）"
            )
        self.host.health(runtime=True)
        # Reinstalling changes the API Key; refresh CLI credentials so `aenv pull` does not return 401.
        credentials = self.host.persist_cli_credentials()
        p2p = self.host.disable_unavailable_p2p()
        return [
            ("CRI Runtime", version),
            ("CLI 凭据", credentials),
            ("快照 P2P", p2p),
        ]

    def check_registry_host(self, image: str) -> None:
        """Ensure the image registry host is covered by the Harbor certificate SAN."""

        # Do not shadow the module alias host (agentenv_host).
        registry_host, _, port = image.split("/", 1)[0].partition(":")
        port = port or "443"
        valid = host.certificate_hosts(registry_host, port)
        if not valid or registry_host in valid:
            return
        candidates = sorted(
            item for item in valid if item not in ("127.0.0.1", "::1", "localhost")
        )
        hint = f"，应改为 {candidates[0]}:{port}" if candidates else ""
        raise CliError(
            f"模板镜像的仓库地址 {registry_host}:{port} 不在 Harbor 证书 SAN 内"
            f"（证书覆盖: {', '.join(sorted(valid))}）{hint}。"
            "请修正 agentenv.toml 的 image 后重试。"
        )
    def ensure_template_image(self) -> list[tuple[str, str]]:
        """Ensure the template base image is in Harbor and align agentenv.toml to the tar's RepoTag."""

        ref = self.config.image
        notes: list[tuple[str, str]] = []
        compat = bundle_compat_for(self)
        tar = self.bundle / compat.agentenv_template_tar
        actual = image_from_tar(tar) if tar.is_file() else ""
        aligned = ref
        if actual:
            configured_host = ref.split("/", 1)[0]
            local_host = local_harbor_host()
            host_only, _, configured_port = configured_host.partition(":")
            configured_port = configured_port or "443"
            use_local = _is_placeholder_host(configured_host)
            if not use_local and local_host and configured_host != local_host:
                try:
                    reachable = bool(
                        host.certificate_hosts(host_only, configured_port)
                    )
                except Exception:
                    reachable = False
                use_local = not reachable
            if use_local:
                if not local_host:
                    raise CliError(
                        f"agentenv.toml 的 image 仓库 {configured_host} 不可用，"
                        "且无法从 /opt/e2b-infra/.env 解析本机 Harbor 地址；"
                        "请先把 image 改为可达的 Harbor 镜像引用（例如 "
                        f"<Harbor>:30443/{actual.split('/', 1)[-1]}）后重试"
                    )
                aligned = align_template_image(ref, actual, local_host)
            else:
                aligned = align_template_image(ref, actual)
        if aligned != ref:
            changed = rewrite_config_image(self.request.config, aligned)
            self.config = replace(self.config, image=aligned)
            stored = self.record.get("config")
            if isinstance(stored, dict):
                stored["image"] = aligned
            self.save()
            notes.append(
                (
                    "模板镜像配置",
                    f"{ref} → {aligned}，按 {tar.name} 实际镜像"
                    + ("，已写回 toml" if changed else ""),
                )
            )
            ref = aligned

        if not tar.is_file():
            notes.append(("模板底包", "离线包未提供底包，跳过；需 Harbor 已有该镜像"))
            return notes

        self.command(["docker", "load", "-i", str(tar)], timeout=900)
        listed = output(
            ["docker", "images", "--format", "{{.Repository}}:{{.Tag}}"], timeout=20
        )
        candidates = [line.strip() for line in listed.splitlines() if line.strip()]
        source = actual if actual and actual in candidates else ""
        if not source:
            suffix = ref.rsplit("/", 1)[-1]
            source = next(
                (
                    line
                    for line in candidates
                    if line == suffix or line.endswith("/" + suffix)
                ),
                "",
            )
        if not source:
            available = sorted(
                {
                    line.strip()
                    for line in listed.splitlines()
                    if "openeuler" in line or "ubuntu" in line
                }
            )
            raise CliError(
                f"从 {tar.name} 导入后未找到镜像 {actual or suffix}。"
                f"底包实际镜像为 {', '.join(available) or '未知'}；"
                "请将 agentenv.toml 的 image 改为与底包 tag 一致的完整引用"
                f"（例如 <Harbor>:30443/e2b-orchestration/{bundle_compat_for(self).agentenv_template_image}），"
                "或提供与 image 匹配的 images/ 底包 tar。"
            )
        try:
            self.command(["docker", "tag", source, ref], timeout=120)
            self.command(["docker", "push", ref], timeout=1800)
        except CliError as exc:
            raise CliError(
                f"{exc}；推送模板镜像到 {ref} 失败，请确认已登录 Harbor"
                "（docker login <Harbor>，组合安装时由 E2B 步骤完成登录）"
                "且仓库允许推送"
            ) from exc
        notes.append(("模板底包", f"{source} → {ref}"))
        return notes

    def template(self) -> list[tuple[str, str]]:
        self.check_registry_host(self.config.image)
        # Check snapshot backend first: p2p_enabled=true makes sandbox creation return 500.
        p2p = self.host.disable_unavailable_p2p()

        def query() -> dict | None:
            rows = json.loads(
                self.host.with_credentials(
                    ["aenv", "template", "list", "--output", "json"]
                )
            )
            matches = [
                t
                for t in rows
                if self.config.template in (*t.get("aliases", []), *t.get("names", []))
            ]
            if len(matches) > 1:
                raise CliError("AgentENV 验收模板别名重复")
            if not matches:
                return None
            selected = matches[0]
            status = selected.get("buildStatus")
            if status != "ready":
                # Delete a same-name template left in error state, otherwise retries stay stuck.
                template_id = selected.get("templateID") or selected.get("buildID") or ""
                if template_id:
                    self.host.with_credentials(
                        ["aenv", "template", "delete", template_id]
                    )
                return None
            return selected

        selected = query()
        if selected is None:
            image = self.config.image
            demo_tar = bundle_compat_for(self).agentenv_demo_base_tar
            archive = self.bundle / demo_tar
            local = host.use_local_registry(self.bundle, image)
            if local and not archive.is_file():
                raise CliError(f"离线验收 Registry 缺少基础镜像归档: {demo_tar}")
            with ExitStack() as registry:
                if archive.is_file():
                    repository, _, digest = image.partition("@")
                    if ":" in repository.rsplit("/", 1)[1]:
                        repository = repository.rsplit(":", 1)[0]
                    published = f"{repository}:agentenv-offline-{sha256(archive)}"
                    if local:
                        registry.enter_context(self.host.local_registry(self.bundle))
                    self.host.publish_template_image(
                        archive, published, digest=digest, plain_http=local
                    )
                    image = f"{repository}@{digest}" if digest else published
                self.host.with_credentials(
                    ["aenv", "pull", image, "--name", self.config.template],
                    timeout=3600,
                )
            selected = query()
        if not selected or not selected.get("templateID"):
            raise CliError("离线模板构建后未解析到预期别名")
        self.template_id = selected["templateID"]
        return [
            ("模板", f"{self.config.template}，{self.template_id}"),
            ("快照 P2P", p2p),
        ]

    def mux(self) -> list[tuple[str, str]]:
        endpoint, state = self.host.mux()
        self.remember("mux_endpoint", endpoint)
        self.remember("mux_state", str(state))
        self.host.kubelet(endpoint)
        return [("kubelet CRI 端点", endpoint)]

    def admission(self) -> list[tuple[str, str]]:
        self.cluster.runtime_class()
        self.cluster.webhook(self.bundle / "helm", self.host.key())
        return [("统一 Webhook", "AgentENV 准入已就绪")]

    def verify(self) -> list[tuple[str, str]]:
        self.cluster.ensure_namespace()
        self.host.health(runtime=True)
        # Reinstalling restores config.toml defaults (p2p_enabled = true); confirm again.
        p2p = self.host.disable_unavailable_p2p()
        endpoint = self.changes["mux_endpoint"]
        state = Path(self.changes["mux_state"])
        if self.host.check_kubelet() != endpoint:
            raise CliError("kubelet 未指向 AgentENV 所在的 mux")
        self.cluster.wait_node()
        self.cluster.verify_webhook()
        for template in (self.template_id, self.config.template):
            try:
                self.cluster.probe(template, endpoint, state, self.host.key())
            except CliError as exc:
                # Dead warm-pool sockets cause 'file backend ... Connection refused'; restart aenv once.
                if "Failed to load snapshot with file backend" not in str(exc):
                    raise
                print(warning("检测到失效的沙箱池，重启 aenv 后重试验收"))
                self.host.start_service(restart=True)
                self.host.health(runtime=True)
                self.cluster.probe(template, endpoint, state, self.host.key())
        return [
            ("Pod 生命周期", "模板 ID / 别名 创建、SDK 执行、删除均通过"),
            ("快照 P2P", p2p),
        ]


    def release_vm_pool(self) -> tuple[str, str] | None:
        """Disable the warm pool and wait for Firecracker processes to exit; restart aenv to drain."""

        config_path = self.host.config_path()
        was_active = self.host.active("aenv")
        if not config_path.is_file() and not was_active:
            return None
        backup: Path | None = None
        if config_path.is_file():
            text = config_path.read_text(encoding="utf-8")
            patched = self._pool_disabled(text)
            if patched != text:
                backup = config_path.with_name(config_path.name + ".pool-bak")
                backup.write_text(text, encoding="utf-8")
                config_path.write_text(patched, encoding="utf-8")
        failure: BaseException | None = None
        try:
            if self.host.active("aenv"):
                # Restart first so the old instance drains the pool; the new one starts no prewarmed VMs.
                self.command(["systemctl", "restart", "aenv"], timeout=180)
                self.command(["systemctl", "stop", "aenv"], timeout=180)
            waited = 0
            while waited <= POOL_DRAIN_TIMEOUT:
                found = run(["pgrep", "-f", FIRECRACKER_PATTERN], timeout=15)
                if found.returncode != 0:
                    break
                time.sleep(POOL_DRAIN_INTERVAL)
                waited += POOL_DRAIN_INTERVAL
            else:
                raise CliError(
                    f"预热池在 {POOL_DRAIN_TIMEOUT}s 内未清空；"
                    "请手工确认 pgrep -f '^/var/lib/aenv/deps/firecracker/' 后重试"
                )
        except BaseException as exc:
            failure = exc
            raise
        finally:
            if backup is not None:
                config_path.write_text(backup.read_text(encoding="utf-8"), encoding="utf-8")
                backup.unlink()
            if was_active and not self.host.active("aenv"):
                try:
                    self.command(["systemctl", "start", "aenv"], timeout=180)
                    # The CRI Runtime socket is absent after a retry that
                    # already deactivated back to native AgentENV.
                    self.host.health()
                except BaseException as restart_error:
                    if failure is None:
                        raise
                    print(warning(f"恢复原生 AgentENV 服务失败: {restart_error}"))
        return ("预热池", "已释放")

    @staticmethod
    def _pool_disabled(text: str) -> str:
        """Disable [pool] watermarks and [pool.firecracker] prewarming while preserving comments."""

        section = ""
        out = []
        for line in text.splitlines():
            match = re.match(r"^\[([^\]]+)\]", line.strip())
            if match:
                section = match.group(1).strip()
            stripped = line.strip()
            if section == "pool":
                if stripped.startswith("low_watermark"):
                    line = "low_watermark = 0"
                elif stripped.startswith("high_watermark"):
                    line = "high_watermark = 0"
            elif section == "pool.firecracker":
                if stripped.startswith("enabled"):
                    line = "enabled = false"
                elif stripped.startswith("startup_prewarm"):
                    line = "startup_prewarm = false"
            out.append(line)
        return "\n".join(out) + "\n"

    def restore(self) -> list[tuple[str, str]]:
        self.require_no_sandbox()
        pool_note = self.release_vm_pool()
        # Drifted files only warn; restore_cri decides per file what to roll back.
        self.host.forget_drifted_files()
        self.cluster.check_restore()
        self.cluster.restore_webhook()
        self.cluster.restore_runtime_class()
        self.host.restore_cri()
        if (
            self.changes.get("runtime_activation")
            and rpm_query("agentenv") != "missing"
            and self.command([host.CONTROL, "status"]) != "native"
        ):
            # Vendor script overwrites /usr/local/bin/server; stop processes first (Text file busy).
            self.host.stop_runtime_service()
            self.host.with_credentials([host.CONTROL, "deactivate", "--drained"])
            self.command([host.CONTROL, "status"], expected="native")
        if (
            self.changes.get("runtime_activation")
            and not self.changes.get("native_started")
            and not self.host.active("aenv")
        ):
            # Deactivation stops aenv to replace its runtime binary. Restore a
            # previously running native service before verification; this also
            # repairs a retry after the RPM was already removed by a later step.
            self.host.start_service(restart=True)
        notes = [("接入", "已恢复")]
        if pool_note:
            notes.insert(0, pool_note)
        notes.extend(self.cluster.cleanup_webhook_leftovers())
        # Delete the verification namespace only if this tool created it.
        created = self.changes.pop("namespace_created", "")
        if created:
            self.command(
                self.cluster.kubectl(
                    "delete", "namespace", created,
                    "--ignore-not-found", "--wait=false",
                ),
                timeout=120,
            )
            notes.append(("验收命名空间", f"{created}，已删除"))
        return notes

    def remove(self) -> list[tuple[str, str]]:
        if rpm_query("agentenv") != "missing":
            self.command([host.CONTROL, "status"], expected="native")
            if rpm_query("agentenv") != self.record.get("package"):
                raise CliError("当前 AgentENV RPM 与安装记录不一致")
            self.command(["rpm", "-e", "--test", "agentenv"])
            self.command(["rpm", "-e", "agentenv"])
        if rpm_query("agentenv") != "missing":
            raise CliError("AgentENV CRI RPM 仍然存在")
        return [("AgentENV CRI RPM", "已移除")]

    def verify_native(self) -> list[tuple[str, str]]:
        if self.host.active("aenv"):
            self.host.health()
            if self.changes.get("native_started"):
                self.command(["systemctl", "stop", "aenv"])
        elif not self.changes.get("native_started"):
            raise CliError("原生 AgentENV 服务未运行，无法核验")
        self.cluster.wait_node()
        self.host.check_kubelet()
        return [("原生服务、Kubernetes 和 CRI", "已核验")]


class AgentEnvProduct:
    scope = frozenset({"agentenv"})
    spec = ProductSpec(
        id="agentenv",
        label="AgentENV",
        package="agentenv",
        description="在 Kubernetes 节点离线部署 AgentENV CRI。",
    )

    def optional_components(self):
        return ()

    def is_installed(self) -> bool:
        return rpm_query(self.spec.package) != "missing"

    def install_steps(self) -> list[tuple[str, str]]:
        return list(STEPS)

    def uninstall_steps(self) -> list[tuple[str, str]]:
        return list(UNINSTALL)

    def uninstall_targets(self) -> tuple[str, ...]:
        return ("agentenv",)

    def install(self, request: InstallRequest) -> None:
        if (
            request.config is None
            or not request.drained
            or request.resume_from is not None
        ):
            raise CliError("AgentENV 需要 --config、--drained，失败后请直接重试")
        config = Config.load(request.config)
        config, image_note = normalize_image_config(config, request.config)
        if image_note:
            print("  " + image_note)
        with installer_lock(), ExitStack() as tools:
            request.state.reload()
            flow = AgentEnvRun(request, config)
            record = flow.record
            # Complete only when the ledger is intact; stale complete records must not short-circuit installs.
            previous_complete = (
                record.get("status") == "complete"
                and bool(record.get("config"))
                and not record.get("failed_step")
                and bool(flow.changes.get("mux_endpoint"))
            )
            pending_ledger = set(flow.changes) & {
                "runtime_activation", "files", "rpm_added", "native_started"
            }
            if pending_ledger and not previous_complete:
                raise CliError("检测到未回退的 AgentENV 安装，请先卸载再重试")
            tools.enter_context(flow.offline_tools())
            if previous_complete:
                flow.preflight()
                flow.template()
                flow.verify()
                finish_install(self.spec.label, indent=2)
                return
            functions = (
                flow.bootstrap,
                flow.preflight,
                flow.install_packages,
                flow.native,
                flow.activate,
                flow.ensure_template_image,
                flow.template,
                flow.mux,
                flow.admission,
                flow.verify,
            )
            backup = backup_root() / (
                "agentenv-" + dt.datetime.now(dt.UTC).strftime("%Y%m%d-%H%M%S-%f")
            )
            backup.mkdir(mode=0o700, parents=True)
            flow.record["backup_dir"] = str(backup)
            # Keep the previous ledger: rollback must only undo this run's changes.
            inherited = dict(flow.changes)
            runner = StepRunner(
                request.state,
                ("agentenv",),
                command_runner=flow.runner,
                progress=request.progress,
            )
            try:
                runner.execute(
                    [Step(*step, fn) for step, fn in zip(STEPS, functions, strict=True)]
                )
            except BaseException as exc:  # noqa: BLE001 - includes Ctrl-C during rollback
                touched = set(flow.changes) - set(inherited)
                if touched & {"runtime_activation", "files", "rpm_added", "native_started"}:
                    flow.record["status"] = "rollback-required"
                    flow.save()
                    try:
                        if touched & {"runtime_activation", "files"}:
                            flow.restore()
                        if "rpm_added" in touched:
                            flow.remove()
                        if "native_started" in touched:
                            flow.verify_native()
                        pending = bool(flow.changes.get("native_pending"))
                        for key in touched:
                            flow.changes.pop(key, None)
                        if pending:
                            flow.changes["native_pending"] = True
                    except BaseException as rollback_error:  # noqa: BLE001 - persist any rollback failure
                        flow.record["status"] = "rollback-required"
                        flow.save()
                        raise CliError(
                            f"安装失败，回退需人工介入: {rollback_error}"
                        ) from exc
                flow.record["status"] = "failed"
                flow.save()
                if isinstance(exc, KeyboardInterrupt):
                    raise
                if not isinstance(exc, Exception):
                    raise
                raise CliError(str(exc)) from exc
        finish_install(self.spec.label, indent=2)

    def uninstall(self, request: UninstallRequest) -> None:
        if not request.drained or request.purge_runtime_data or not request.keep_harbor:
            raise CliError("AgentENV 卸载需要 --drained，并保留 Harbor 和运行时数据")
        with installer_lock(), ExitStack() as tools:
            request.state.reload()
            record = request.state.product("agentenv")
            if not record.get("config"):
                # Node config is unrecorded, so only manual rollback is possible.
                if rpm_query("agentenv") != "missing":
                    raise CliError(
                        "缺少本工具的 AgentENV 安装记录，请按部署指南手动回退"
                    )
                return
            if not record.get("changes") and rpm_query("agentenv") == "missing":
                return
            if not record.get("changes") and rpm_query("agentenv") != record.get("package"):
                raise CliError(
                    "缺少本工具的 AgentENV 安装记录，且当前 RPM 与记录版本不一致，"
                    "请按部署指南手动回退"
                )
            config = Config(**record["config"])
            flow = AgentEnvRun(
                InstallRequest(
                    Path(record.get("bundle") or "."), request.state, verbose=request.verbose
                ), config
            )
            tools.enter_context(flow.offline_tools())
            if not record.get("changes"):
                # Ledger lost but RPM version matches: rebuild it from baseline + live state for operator review.
                notes = flow.rebuild_changes()
                if not flow.changes:
                    raise CliError(
                        "无法从节点状态重建 AgentENV 回退台账，请按部署指南手动回退"
                    )
                print(section_rule("回退台账", terminal_width(), indent=2))
                print("    " + kv_line("说明", "安装记录缺失，已按节点现状重建"))
                for note, detail in notes:
                    print("    " + kv_line(note, detail))
                print()
            if config.release != "e2b-api" and record["changes"].get("helm_revision") is not None:
                registration = flow.cluster.get("mutatingwebhookconfiguration", "e2b-webhook")
                has_e2b_rule = any(
                    "batchsandboxes" in rule.get("resources", [])
                    for webhook in registration.get("webhooks", [])
                    for rule in webhook.get("rules", [])
                )
                if has_e2b_rule:
                    releases = flow.cluster.command(
                        flow.cluster.helm("list", "--deployed", "--filter", "^e2b-api$", "-o", "json")
                    )
                    if json.loads(releases):
                        raise CliError(
                            "e2b-api 可能仍在使用共享 Webhook，请先协调 E2B 再回退 AgentENV 配置"
                        )
            functions = (flow.restore, flow.remove, flow.verify_native)
            runner = StepRunner(
                request.state,
                ("agentenv",),
                command_runner=flow.runner,
                progress=request.progress,
                log_prefix="uninstall-agentenv-",
            )
            try:
                runner.execute(
                    [
                        Step(*step, fn)
                        for step, fn in zip(UNINSTALL, functions, strict=True)
                    ]
                )
            except (Exception, KeyboardInterrupt):
                record["status"] = "rollback-required"
                request.state.save()
                raise
            record.update(status="uninstalled", changes={})
            request.state.reset_product_steps("agentenv")
            request.state.save()
        print(accent(f"\n  {self.spec.label} 卸载完成", bold=True))
        print("    说明  已卸载 AgentENV CRI，保留原生 AgentENV 与共享服务")
