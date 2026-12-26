"""AgentENV host offline installation and shared CRI configuration."""

from __future__ import annotations

import base64
import ipaddress
import json
import mmap
import os
import re
import shlex
import shutil
import stat
import tarfile
import tempfile
import time
from contextlib import contextmanager
from pathlib import Path

import tomllib

from ..core.bundle_compat import bundle_compat_for
from ..core.env import listener_pids, tcp_listener_rows
from ..core.errors import CliError
from ..core.exec import run
from ..core.paths import AGENTENV_HTTP_PORT, E2B_DIR
from ..style import warning

HOME = Path("/var/lib/aenv")
AENV_ENV = Path("/etc/default/aenv")
BIN = Path("/usr/local/bin")
AENV_UNIT = Path("/etc/systemd/system/aenv.service")
MUX_UNIT = Path("/etc/systemd/system/cri-multiplex.service")
MUX_DROPIN = (
    MUX_UNIT.with_name("cri-multiplex.service.d") / "zz-agentenv-installer.conf"
)
KUBELET_FLAGS = Path("/var/lib/kubelet/kubeadm-flags.env")
KUBELET_OVERRIDE = KUBELET_FLAGS.with_name("kasandbox-agentenv-flags.env")
KUBELET_DROPIN = Path(
    "/etc/systemd/system/kubelet.service.d/zz-agentenv-installer.conf"
)
RUNTIME = "unix:///run/aenv/agentenv-runtime.sock"
MUX = "unix:///run/cri-multiplex.sock"
CONTAINERD = "unix:///run/containerd/containerd.sock"
STATE_DIR = "/var/lib/cri-multiplex/state"
CONTROL = "agentenv-runtime-package"
ASSETS = ("aenv-linux-aarch64.tar.gz", "aenv-server-linux-aarch64.tar.gz")
LOCAL_REGISTRY = "127.0.0.1:4991"
REGISTRY_BINARY = "tools/registry"
TEMPLATE_IMAGE = "images/agentenv-demo-base-arm64.tar"

AENV_SERVICE = """[Unit]
Description=AgentENV Server
After=network.target

[Service]
User=aenv
Group=aenv
SupplementaryGroups=kvm
EnvironmentFile=/etc/default/aenv
ExecStart=/usr/local/bin/server
RuntimeDirectory=aenv
RuntimeDirectoryMode=0750
AmbientCapabilities=CAP_NET_ADMIN CAP_SYS_ADMIN
CapabilityBoundingSet=CAP_NET_ADMIN CAP_SYS_ADMIN
NoNewPrivileges=true
UMask=0027
LimitNOFILE=1048576
LimitMEMLOCK=infinity
Restart=on-failure
RestartSec=5
KillMode=process
TimeoutStopSec=30

[Install]
WantedBy=multi-user.target
"""


def certificate_hosts(host: str, port: str) -> set[str]:
    """Return the IP/DNS names in the SAN of the ``host:port`` certificate."""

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
    except (OSError, CliError):
        return set()
    if result.returncode != 0 or not result.stdout:
        return set()
    ips = set(re.findall(r"IP Address:([0-9.]+)", result.stdout))
    names = set(re.findall(r"DNS:([^,\s]+)", result.stdout))
    return ips | names


def systemd_arguments(args: list[str]) -> str:
    return " ".join(
        json.dumps(arg.replace("%", "%%").replace("$", "$$"), ensure_ascii=False)
        for arg in args
    )


def split_flags(args: list[str], names: set[str]) -> tuple[list[str], dict[str, str]]:
    remaining = []
    found = {}
    index = 0
    while index < len(args):
        arg = args[index]
        name, equal, value = arg.lstrip("-").partition("=")
        if arg.startswith("-") and name in names:
            if name in found:
                raise CliError(f"启动参数重复: {name}")
            if not equal:
                if name == "agentenv-enabled":
                    value = "true"
                else:
                    index += 1
                    if index >= len(args) or args[index].startswith("-"):
                        raise CliError(f"启动参数缺值: {name}")
                    value = args[index]
            found[name] = value
        else:
            remaining.append(arg)
        index += 1
    return remaining, found


def device(path: str) -> bool:
    try:
        return stat.S_ISCHR(os.stat(path).st_mode)
    except FileNotFoundError:
        return False


def atomic_write(path: Path, payload: bytes, mode: int = 0o644) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, temp = tempfile.mkstemp(prefix=f".{path.name}.", dir=path.parent)
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(payload)
            handle.flush()
            os.fsync(handle.fileno())
        Path(temp).chmod(mode)
        os.replace(temp, path)
    finally:
        Path(temp).unlink(missing_ok=True)


def encode(payload: bytes) -> str:
    return base64.b64encode(payload).decode("ascii")


def use_local_registry(bundle: Path, image: str) -> bool:
    return image.startswith(LOCAL_REGISTRY + "/") and (bundle / REGISTRY_BINARY).is_file()


class AgentEnvHost:
    def __init__(self, flow):
        self.flow = flow
        self.command = flow.command
        self.changes = flow.changes

    def property(self, unit: str, name: str) -> str:
        return self.command(["systemctl", "show", unit, "--property", name, "--value"])

    def active(self, unit: str) -> bool:
        return self.property(unit, "ActiveState") == "active"

    def check_api_port(self, *, fresh: bool) -> None:
        active = not fresh and self.active("aenv")
        if active:
            bind = "127.0.0.1"
        elif fresh or self.changes.get("native_pending"):
            bind = self.flow.config.bind.rsplit(":", 1)[0]
        else:
            # Reuse the listening config of an installed service; when stopped, check all addresses.
            bind = "0.0.0.0"
        port = AGENTENV_HTTP_PORT
        conflicts = tcp_listener_rows(port, bind)
        if not conflicts:
            return
        if active:
            pid = self.property("aenv", "MainPID")
            if pid != "0" and all(listener_pids(row) == {pid} for row in conflicts):
                self.health()
                return
        raise CliError(
            f"AgentENV 需要的 {bind}:{port}/TCP 被占用或无法确认属于 aenv.service:\n"
            + "\n".join(conflicts)
        )

    def health(self, *, runtime: bool = False, timeout: float = 120) -> None:
        """Wait until aenv is usable: 3 consecutive 204s, plus the runtime socket."""

        deadline = time.monotonic() + timeout
        streak = 0
        while time.monotonic() < deadline:
            result = run(
                [
                    "curl",
                    "-fsS",
                    "-o",
                    "/dev/null",
                    "-w",
                    "%{http_code}",
                    "--noproxy",
                    "*",
                    "--max-time",
                    "3",
                    f"http://127.0.0.1:{AGENTENV_HTTP_PORT}/health",
                ],
                timeout=5,
            )
            healthy = (
                result.returncode == 0
                and result.stdout == "204"
                and (not runtime or Path(RUNTIME.removeprefix("unix://")).is_socket())
            )
            streak = streak + 1 if healthy else 0
            if streak >= 3:
                return
            time.sleep(1)
        raise CliError("AgentENV HTTP 或 Runtime socket 未就绪，请检查 aenv.service")

    def runtime_network_config(self) -> tuple[dict, str]:
        pid = self.property("aenv", "MainPID")
        configured = ""
        try:
            if pid.isdecimal() and int(pid) > 1:
                entries = (Path("/proc") / pid / "environ").read_bytes().split(b"\0")
                for entry in entries:
                    if entry.startswith(b"AENV_CONFIG_PATH="):
                        configured = os.fsdecode(entry.partition(b"=")[2]).strip()
                        if configured and not Path(configured).is_absolute():
                            configured = str(
                                (Path("/proc") / pid / "cwd").resolve() / configured
                            )
                        break
            elif self.property("aenv", "LoadState") != "not-found":
                entries = shlex.split(self.property("aenv", "Environment"))
                env_files = self.property("aenv", "EnvironmentFiles")
                for name, optional in re.findall(
                    r"(.*?) \(ignore_errors=(yes|no)\)", env_files
                ):
                    path = Path(name.strip())
                    if optional == "yes" and not path.exists():
                        continue
                    entries.extend(
                        assignment
                        for line in path.read_text(encoding="utf-8").splitlines()
                        if line.lstrip().startswith("AENV_CONFIG_PATH=")
                        for assignment in shlex.split(line, comments=True)
                    )
                configured = next(
                    (
                        entry.partition("=")[2]
                        for entry in reversed(entries)
                        if entry.startswith("AENV_CONFIG_PATH=")
                    ),
                    "",
                ).strip()
            if configured and not Path(configured).is_absolute():
                raise CliError(
                    "aenv.service 的 AENV_CONFIG_PATH 必须为绝对路径才能预检网段"
                )
            path = Path(configured) if configured else HOME / "config/config.toml"
            if configured or path.exists():
                return tomllib.loads(path.read_text(encoding="utf-8")), str(path)
            assets = bundle_compat_for(self.flow).agentenv_native_assets
            archive = self.flow.bundle / "native" / assets[1]
            with tarfile.open(archive, "r:gz") as tar:
                member = next(
                    member
                    for member in tar
                    if member.isfile()
                    and member.name.removeprefix("./") == "default.toml"
                )
                with tar.extractfile(member) as handle:
                    return tomllib.loads(
                        handle.read().decode()
                    ), f"{archive}:default.toml"
        except (OSError, ValueError, StopIteration, tarfile.TarError) as exc:
            raise CliError(
                "无法读取 aenv.service 或离线包中的 AgentENV 网络配置"
            ) from exc

    #: Fresh installs read default.toml from the bundle;
    #: rewriting waits until after S4 extraction.
    BUNDLE_TEMPLATE_SUFFIX = ":default.toml"

    def check_network(
        self, cluster_networks: list[tuple[str, str]]
    ) -> dict[str, str]:
        """Validate internal networks; return a relocation plan when the config is not on disk."""

        config, source = self.runtime_network_config()
        configured = config.get("network", {})
        internal = (
            configured.get("internal", {}) if isinstance(configured, dict) else None
        )
        if not isinstance(internal, dict):
            raise CliError(f"{source} 的 network.internal 必须是 TOML 配置表")
        settings = (
            ("host_interaction_cidr", "10.11.0.0/16", 32768),
            ("veth_cidr", "10.12.0.0/16", 65536),
        )
        networks = []
        for name, default, minimum in settings:
            try:
                value = internal.get(name, default)
                if not isinstance(value, str):
                    raise TypeError("expected a string")
                network = ipaddress.IPv4Network(value, strict=False)
            except (TypeError, ValueError) as exc:
                raise CliError(
                    f"{source} 中的 network.internal.{name} 不是有效 IPv4 网段"
                ) from exc
            if network.num_addresses < minimum:
                raise CliError(
                    f"{source} 中的 network.internal.{name} 至少需要 {minimum} 个地址"
                )
            networks.append(network)
        if networks[0].overlaps(networks[1]) or any(
            network.overlaps(ipaddress.IPv4Network("169.254.0.20/30"))
            for network in networks
        ):
            raise CliError(f"{source} 的 AgentENV 内部网段互相重叠或覆盖 VM 固定链路")

        # A running AgentENV may still keep its own prewarmed NICs; ignore those.
        own_veth = self.active("aenv")
        occupied = list(cluster_networks)
        for route in json.loads(
            self.command(["ip", "-j", "-4", "route", "show", "table", "all"])
        ):
            dest, dev = route.get("dst", "default"), route.get("dev", "")
            if dest not in ("default", "0.0.0.0/0") and not (
                own_veth and re.fullmatch(r"aenv-veth-[0-9]+", dev)
            ):
                occupied.append(
                    (
                        dest,
                        f"宿主机路由 {dest} dev {dev}" if dev else f"宿主机路由 {dest}",
                    )
                )
        for iface in json.loads(self.command(["ip", "-j", "-4", "addr", "show"])):
            dev = iface["ifname"]
            if own_veth and re.fullmatch(r"aenv-veth-[0-9]+", dev):
                continue
            for addr in iface.get("addr_info", []):
                cidr = f"{addr['local']}/{addr['prefixlen']}"
                occupied.append((cidr, f"宿主机接口 {dev} ({cidr})"))
        conflicts: list[tuple[str, ipaddress.IPv4Network, str]] = []
        for observed, owner in occupied:
            subnet = ipaddress.ip_network(observed, strict=False)
            if subnet.version != 4:
                continue
            for (name, _, _), network in zip(settings, networks, strict=True):
                if network.overlaps(subnet):
                    conflicts.append((name, network, owner))
        if not conflicts:
            return

        # E2B and others use the same default 10.11/10.12 ranges, so relocate AgentENV on conflict.
        if not source.endswith(self.BUNDLE_TEMPLATE_SUFFIX):
            # Config on disk: rewrite directly if writable; otherwise report the error instead of editing.
            relocated = self.relocate_networks(
                source, settings, networks, occupied, cluster_networks
            )
            if relocated:
                print(warning(relocated))
                return {}
            name, network, owner = conflicts[0]
            raise CliError(
                f"AgentENV 网段冲突: {source} 的 network.internal.{name}={network} "
                f"与 {owner} 重叠，请为 AgentENV 配置独立网段"
            )
        # Config not on disk yet (bundled default.toml): decide here and write after S4 extraction.
        plan = self.plan_network_pool(occupied, cluster_networks)
        if plan:
            return plan
        name, network, owner = conflicts[0]
        raise CliError(
            f"AgentENV 网段冲突: {source} 的 network.internal.{name}={network} "
            f"与 {owner} 重叠，且候选池已耗尽，请为 AgentENV 配置独立网段"
        )

    #: Candidate /16 pairs: 10.21/10.22, 10.31/10.32, ...
    NETWORK_POOL_BASES = tuple(range(21, 250, 10))
    #: Fallback pairs after 10.x is exhausted: 172.20/172.21, ..., 172.30/172.31.
    NETWORK_POOL_FALLBACK = tuple(range(20, 31))
    #: Fixed VM link; internal networks must not overlap it.
    VM_TAP_LINK = ipaddress.IPv4Network("169.254.0.20/30")

    def candidate_pairs(self) -> list[tuple[str, str]]:
        """Return candidate internal network pairs; both pools stay in the same range."""

        pairs = [
            (f"10.{base}.0.0/16", f"10.{base + 1}.0.0/16")
            for base in self.NETWORK_POOL_BASES
        ]
        pairs.extend(
            (f"172.{base}.0.0/16", f"172.{base + 1}.0.0/16")
            for base in self.NETWORK_POOL_FALLBACK
        )
        return pairs

    def plan_network_pool(
        self,
        occupied: list[tuple[str, str]],
        cluster_networks: list[tuple[str, str]],
    ) -> dict[str, str]:
        """Pick a non-overlapping internal network pair; empty dict if none is found."""

        taken = []
        for value, _owner in [*occupied, *cluster_networks]:
            if "/" not in value:
                continue
            try:
                taken.append(ipaddress.ip_network(value, strict=False))
            except ValueError:
                continue
        for host_cidr, veth_cidr in self.candidate_pairs():
            host = ipaddress.IPv4Network(host_cidr)
            veth = ipaddress.IPv4Network(veth_cidr)
            if host.overlaps(veth) or host.overlaps(self.VM_TAP_LINK) or veth.overlaps(
                self.VM_TAP_LINK
            ):
                continue
            if any(host.overlaps(item) or veth.overlaps(item) for item in taken):
                continue
            return {
                "host_interaction_cidr": host_cidr,
                "veth_cidr": veth_cidr,
            }
        return {}

    def apply_network_plan(self, plan: dict[str, str] | None) -> str:
        """Write the S2 network plan into the extracted ``config/config.toml``."""

        if not plan:
            return ""
        path = HOME / "config/config.toml"
        if not path.is_file():
            return ""
        original = path.read_text(encoding="utf-8")
        text = original
        changes: list[str] = []
        for name in ("host_interaction_cidr", "veth_cidr"):
            want = plan.get(name)
            if not want:
                continue
            match = re.search(rf'(?m)^{name}\s*=\s*"([^"]*)"', text)
            if match is None:
                raise CliError(f"AgentENV 配置缺少 network.internal.{name}: {path}")
            if match.group(1) == want:
                continue
            text = re.sub(
                rf'(?m)^{name}\s*=\s*"[^"]*"', f'{name} = "{want}"', text
            )
            changes.append(f"{name} {match.group(1)} → {want}")
        if not changes:
            return ""
        backup = path.with_name(path.name + ".bak-kasandbox")
        if not backup.exists():
            backup.write_text(original, encoding="utf-8")
        path.write_text(text, encoding="utf-8")
        reloaded = tomllib.loads(path.read_text(encoding="utf-8"))
        internal = (reloaded.get("network") or {}).get("internal") or {}
        for name in ("host_interaction_cidr", "veth_cidr"):
            want = plan.get(name)
            if want and internal.get(name) != want:
                raise CliError(
                    f"AgentENV 网段写入失败：{path} 的 {name} 仍为 {internal.get(name)}"
                )
        if self.active("aenv"):
            # Config is read only at startup; restart for the new networks to take effect.
            self.command(["systemctl", "restart", "aenv"])
            # Wait for health so the next step's `aenv list` does not hit the startup window.
            self.health()
        return f"{path}：" + "；".join(changes)

    #: /16 candidates in order, avoiding E2B 10.11/10.12 and K8s 10.96/10.244.
    RELOCATION_CANDIDATES = (
        "10.21.0.0/16",
        "10.22.0.0/16",
        "10.23.0.0/16",
        "10.24.0.0/16",
        "172.20.0.0/16",
        "172.21.0.0/16",
    )

    def relocate_networks(
        self,
        source: str,
        settings: tuple[tuple[str, str, int], ...],
        networks: list[ipaddress.IPv4Network],
        occupied: list[tuple[str, str]],
        cluster_networks: list[tuple[str, str]],
    ) -> str:
        """Move conflicting networks to free ones and rewrite the config; empty string if not writable."""

        path = Path(source)
        if not path.is_file() or not os.access(path, os.W_OK):
            return ""
        taken = [
            ipaddress.ip_network(value, strict=False)
            for value, _ in occupied
            if "/" in value
        ] + [
            ipaddress.ip_network(value, strict=False)
            for value, _ in cluster_networks
            if "/" in value
        ]
        text = path.read_text(encoding="utf-8")
        changes: list[str] = []
        chosen: list[ipaddress.IPv4Network] = []
        for name, _, _ in settings:
            current = next(
                (network for key, network in zip((s[0] for s in settings), networks) if key == name),
                None,
            )
            if current is None:
                continue
            clashes = any(current.overlaps(item) for item in taken) or any(
                current.overlaps(item) for item in chosen
            )
            if not clashes:
                chosen.append(current)
                continue
            replacement = next(
                (
                    ipaddress.IPv4Network(candidate)
                    for candidate in self.RELOCATION_CANDIDATES
                    if not any(
                        ipaddress.IPv4Network(candidate).overlaps(item)
                        for item in [*taken, *chosen]
                    )
                ),
                None,
            )
            if replacement is None:
                return ""
            text = re.sub(
                rf'(?m)^{name}\s*=\s*"[^"]*"',
                f'{name} = "{replacement}"',
                text,
            )
            chosen.append(replacement)
            changes.append(f"{name} {current} → {replacement}")
        if not changes:
            return ""
        backup = path.with_name(path.name + ".bak-kasandbox")
        if not backup.exists():
            backup.write_text(path.read_text(encoding="utf-8"), encoding="utf-8")
        path.write_text(text, encoding="utf-8")
        return (
            f"AgentENV 默认网段与现有路由冲突，已改为独立网段：{path}；"
            + "；".join(changes)
            + f"；原文件备份为 {backup.name}"
        )

    def native_leftovers(self) -> list[str]:
        """Native install files left behind when aenv.service is not registered."""

        return [
            str(path)
            for path in (BIN / "server", BIN / "aenv", AENV_ENV, HOME)
            if path.exists()
        ]

    def _adopt_own_leftovers(self) -> bool:
        """Whether leftover native files come from a previous install by this tool."""

        state = getattr(self.flow, "state", None)
        record = {}
        if state is not None:
            record = ((state.data.get("products") or {}).get("agentenv")) or {}
        if not isinstance(record, dict) or not record:
            return False
        try:
            version = self.command(["aenv", "--version"])
        except (CliError, OSError):
            return False
        return bool(re.search(r"\b0\.2\.4\b", version or ""))

    def preflight(self) -> None:
        if not device("/dev/kvm"):
            raise CliError("缺少 /dev/kvm")
        if (
            not device("/dev/ublk-control")
            and run(
                ["modinfo", "-k", os.uname().release, "-F", "filename", "ublk_drv"],
                timeout=10,
            ).returncode
        ):
            raise CliError("缺少匹配运行内核的 ublk_drv，请先由管理员准备驱动")
        fresh = self.property("aenv", "LoadState") == "not-found"
        self.check_api_port(fresh=fresh)
        if fresh:
            if not self.changes.get("native_pending"):
                leftovers = self.native_leftovers()
                if leftovers:
                    if self._adopt_own_leftovers():
                        print(
                            warning(
                                "检测到本工具上次安装留下的原生文件，版本一致，按新装继续："
                                + "、".join(leftovers)
                            )
                        )
                        self.changes["native_pending"] = True
                    else:
                        raise CliError(
                            "存在未注册 aenv.service 的原生安装文件: "
                            + "、".join(leftovers)
                            + "（aenv.service LoadState=not-found，但这些路径仍在）。"
                            "请删除残留后重试，或先恢复 aenv.service 再卸载。"
                        )
        elif not self.changes.get("native_pending"):
            if not (BIN / "server").is_file() or not shutil.which("aenv"):
                raise CliError("现有 AgentENV 缺少标准 server 或 CLI")
            version = self.command(["aenv", "--version"])
            if not re.search(r"\b0\.2\.4\b", version):
                raise CliError(f"现有原生 AgentENV 版本与本离线包不兼容: {version}")
        current = self.check_kubelet()
        if self.property("cri-multiplex", "LoadState") != "not-found":
            arguments = self.service_args("cri-multiplex")
            self.check_mux_binary(arguments[0])
            _, flags = split_flags(arguments[1:], {"socket"})
            mux_endpoint = "unix://" + flags.get("socket", MUX.removeprefix("unix://"))
        else:
            mux_endpoint = MUX
        if current not in (CONTAINERD, mux_endpoint):
            raise CliError(
                f"当前 kubelet endpoint 不属于本流程支持的 containerd/mux: {current}"
            )

    def native(self, bundle: Path) -> None:
        if not device("/dev/ublk-control"):
            self.command(["modprobe", "ublk_drv"])
            if shutil.which("udevadm"):
                self.command(["udevadm", "settle", "--timeout=10"])
            if not device("/dev/ublk-control"):
                raise CliError("ublk_drv 加载后缺少 /dev/ublk-control")
        fresh = self.property("aenv", "LoadState") == "not-found"
        if fresh or self.changes.get("native_pending"):
            self.install_native(bundle)
        if not self.active("aenv"):
            self.check_api_port(fresh=fresh)
            if not fresh and not self.changes.get("native_started"):
                self.flow.remember("native_started", True)
            self.command(["systemctl", "start", "aenv"])
        self.health()
        self.flow.remember("native_pending", False)
        user = self.property("aenv", "User") or "root"
        for node in ("/dev/kvm", "/dev/ublk-control"):
            for permission in ("-r", "-w"):
                self.command(["runuser", "-u", user, "--", "test", permission, node])

    def install_native(self, bundle: Path) -> None:
        with tempfile.TemporaryDirectory(prefix="kasandbox-aenv-") as temporary:
            cli, server = (Path(temporary) / name for name in ("cli", "server"))
            assets = bundle_compat_for(self.flow).agentenv_native_assets
            for archive, stage in zip(assets, (cli, server), strict=True):
                stage.mkdir()
                with tarfile.open(bundle / "native" / archive, "r:gz") as tar:
                    try:
                        tar.extractall(stage, filter="data")
                    except (tarfile.TarError, OSError) as exc:
                        raise CliError(f"无法安全解包 {archive}: {exc}") from exc
            required = (
                cli / "aenv",
                cli / "aenv-buildctl",
                server / "server",
                server / "ublk/uvm-ublk-daemon",
                server / "default.toml",
            )
            if not all(path.is_file() and not path.is_symlink() for path in required):
                raise CliError(
                    "原生 AgentENV 离线归档缺少 CLI、server、配置或 ublk daemon"
                )
            deps = server / "deps"
            for name in ("firecracker", "kernel", "tools", "overlaybd", "regctl"):
                if not (deps / name).is_dir() or not any((deps / name).iterdir()):
                    raise CliError(f"原生 AgentENV 归档缺少离线运行依赖: {name}")
            self.flow.remember("native_pending", True)
            if run(["getent", "group", "aenv"], timeout=10).returncode:
                self.command(["groupadd", "--system", "aenv"])
            if run(["id", "-u", "aenv"], timeout=10).returncode:
                self.command(
                    [
                        "useradd",
                        "--system",
                        "--gid",
                        "aenv",
                        "--home-dir",
                        str(HOME),
                        "--no-create-home",
                        "--shell",
                        "/usr/sbin/nologin",
                        "aenv",
                    ]
                )
            for source, dest in (
                (cli / "aenv", BIN / "aenv"),
                (cli / "aenv-buildctl", BIN / "aenv-buildctl"),
                (server / "server", BIN / "server"),
                (server / "ublk/uvm-ublk-daemon", HOME / "ublk/uvm-ublk-daemon"),
            ):
                self.command(["install", "-D", "-m0755", str(source), str(dest)])
            shutil.copytree(deps, HOME / "deps", dirs_exist_ok=True)
            self.command(["chown", "-R", "aenv:aenv", str(HOME / "deps")])
            self.command(["chown", "aenv:aenv", str(HOME)])
            HOME.chmod(0o750)
            config = HOME / "config/config.toml"
            if not config.exists():
                self.command(
                    [
                        "install",
                        "-D",
                        "-m0640",
                        "-o",
                        "root",
                        "-g",
                        "aenv",
                        str(server / "default.toml"),
                        str(config),
                    ]
                )
            env = AENV_ENV
            if not env.exists():
                registry_env = ""
                if use_local_registry(bundle, self.flow.config.image):
                    regctl_config = HOME / "config/installer-regctl.json"
                    atomic_write(
                        regctl_config,
                        json.dumps(
                            {"version": 1, "hosts": {LOCAL_REGISTRY: {"tls": "disabled"}}}
                        ).encode(),
                    )
                    registry_env = f"REGCTL_CONFIG={regctl_config}\n"
                atomic_write(
                    env,
                    (
                        f"API_ADDR={self.flow.config.bind}\nAENV_CONFIG_PATH={config}\n"
                        f"AENV_HOME_PATH={HOME}\nAENV_RUNTIME_PATH=/run/aenv\n"
                        "AENV_VIRTUALIZATION_MODE=kvm\n"
                        f"{registry_env}"
                    ).encode(),
                    0o640,
                )
            self.command(
                [
                    "env",
                    f"AENV_CONFIG_PATH={config}",
                    f"AENV_HOME_PATH={HOME}",
                    "AENV_VIRTUALIZATION_MODE=kvm",
                    str(BIN / "server"),
                    "--setup-host",
                    "--runtime-user",
                    "aenv",
                    "--runtime-group",
                    "aenv",
                ],
                timeout=120,
            )
            if not AENV_UNIT.exists():
                atomic_write(AENV_UNIT, AENV_SERVICE.encode())
            self.command(["systemctl", "daemon-reload"])
            self.command(["systemctl", "enable", "aenv"])

    def key(self) -> bytes:
        source = self.flow.config.key_file or HOME / "secrets/api-key"
        try:
            info = source.stat()
            if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o007:
                raise CliError("AgentENV API Key 需要存放在受限文件")
            data = source.read_bytes().strip()
        except OSError as exc:
            raise CliError(f"无法读取 AgentENV API Key 文件: {source}") from exc
        if not data or any(byte < 33 or byte > 126 for byte in data):
            raise CliError("AgentENV API Key 格式不正确")
        return data

    def load_webhook_image(self, archive: Path, image: str) -> None:
        ctr = ["ctr", "--address", CONTAINERD.removeprefix("unix://"), "-n", "k8s.io"]
        list_images = [*ctr, "images", "ls", "-q"]
        if image in self.command(list_images).splitlines():
            return
        try:
            with tarfile.open(archive, "r:") as tar:
                manifest = json.load(tar.extractfile("manifest.json"))
                if len(manifest) != 1 or manifest[0]["RepoTags"] != [image]:
                    raise ValueError("归档应只包含 Helm chart 中的镜像名和 tag")
                config = json.load(tar.extractfile(manifest[0]["Config"]))
                if (config.get("os"), config.get("architecture")) != ("linux", "arm64"):
                    raise ValueError("镜像架构应为 linux/arm64")
        except (OSError, tarfile.TarError, KeyError, TypeError, ValueError) as exc:
            raise CliError(f"Webhook 镜像归档无效 ({image}): {exc}") from exc
        self.command(
            [*ctr, "images", "import", "--platform", "linux/arm64", str(archive)],
            timeout=1800,
        )
        if image not in self.command(list_images).splitlines():
            raise CliError(f"导入后未找到 Webhook 镜像: {image}")

    def containerd_images(self) -> list[str]:
        """List images in containerd's k8s.io namespace."""

        ctr = ["ctr", "--address", CONTAINERD.removeprefix("unix://"), "-n", "k8s.io"]
        return [
            line.strip()
            for line in self.command([*ctr, "images", "ls", "-q"]).splitlines()
            if line.strip()
        ]

    def tag_containerd_image(self, source: str, target: str) -> None:
        """Tag an existing containerd image so kubelet can pull it locally."""

        ctr = ["ctr", "--address", CONTAINERD.removeprefix("unix://"), "-n", "k8s.io"]
        self.command([*ctr, "images", "tag", source, target])

    @staticmethod
    def webhook_image_candidates(images: list[str], target: str) -> list[str]:
        """Existing images whose repository matches the target's, for auto-tagging."""

        repository = target.rsplit("/", 1)[-1].split(":", 1)[0]
        return sorted(
            image
            for image in images
            if image != target
            and image.rsplit("/", 1)[-1].split(":", 1)[0] == repository
        )

    @contextmanager
    def local_registry(self, bundle: Path):
        if tcp_listener_rows(4991, "127.0.0.1"):
            raise CliError(f"{LOCAL_REGISTRY} 已被占用，无法启动离线验收 Registry")
        with tempfile.TemporaryDirectory(
            prefix="kasandbox-agentenv-registry-", dir=self.flow.record["backup_dir"]
        ) as directory:
            stage = Path(directory)
            binary = stage / "registry"
            shutil.copyfile(bundle / REGISTRY_BINARY, binary)
            binary.chmod(0o755)
            config = stage / "registry.yml"
            atomic_write(
                config,
                json.dumps(
                    {
                        "version": 0.1,
                        "log": {"level": "warn"},
                        "storage": {"filesystem": {"rootdirectory": str(stage / "data")}},
                        "http": {"addr": LOCAL_REGISTRY},
                    }
                ).encode(),
                0o600,
            )
            unit = stage.name + ".service"
            try:
                self.command(
                    [
                        "systemd-run",
                        "--quiet",
                        "--collect",
                        f"--unit={unit}",
                        "--property=Type=exec",
                        "--property=RuntimeMaxSec=2h",
                        "--property=TimeoutStopSec=10s",
                        "--property=NoNewPrivileges=yes",
                        "/usr/bin/env",
                        "-i",
                        str(binary),
                        "serve",
                        str(config),
                    ]
                )
                deadline = time.monotonic() + 20
                ready = False
                while time.monotonic() < deadline:
                    pid = self.property(unit, "MainPID")
                    if not pid.isdecimal() or int(pid) <= 1:
                        break
                    owns_listener = any(
                        pid in listener_pids(row)
                        for row in tcp_listener_rows(4991, "127.0.0.1")
                    )
                    if owns_listener and run(
                        ["curl", "-fsS", "--noproxy", "*", "--max-time", "2",
                         f"http://{LOCAL_REGISTRY}/v2/"],
                        timeout=3,
                    ).returncode == 0:
                        ready = True
                        break
                    time.sleep(0.5)
                if not ready:
                    raise CliError(f"离线验收 Registry 未就绪，请查看 journalctl -u {unit}")
                yield
            finally:
                stopped = self.flow.runner.run(
                    ["systemctl", "stop", unit], timeout=20, check=False
                )
                if stopped.returncode and self.active(unit):
                    raise CliError(f"无法停止离线验收 Registry: {unit}")

    def publish_template_image(
        self, archive: Path, image: str, *, digest: str = "", plain_http: bool = False
    ) -> None:
        bundled = sorted((HOME / "deps/regctl").glob("*/regctl"))
        regctl = shutil.which("regctl") or (
            str(bundled[0]) if len(bundled) == 1 else None
        )
        if not regctl:
            raise CliError("导入 AgentENV 基础镜像需要 regctl，请检查原生归档或节点工具")
        command = [regctl]
        if plain_http:
            command.extend(["--host", f"reg={LOCAL_REGISTRY},tls=disabled"])
        inspect = [
            *command,
            "image", "inspect",
            "--platform", "linux/arm64",
            "--format", r'{{ printf "%s/%s\n" .OS .Architecture }}',
            image,
        ]
        result = self.flow.runner.run(inspect, timeout=90, check=False)
        if result.returncode:
            self.command([*command, "image", "import", image, str(archive)], timeout=1800)
            raw = self.command(inspect, timeout=90)
        else:
            raw = result.stdout
        if "linux/arm64" not in raw.splitlines():
            raise CliError(f"AgentENV 基础镜像缺少 linux/arm64 版本: {image}")
        if digest and self.command([*command, "image", "digest", image], timeout=90) != digest:
            raise CliError(f"基础镜像归档和 agentenv.toml 配置的镜像 digest 不一致: {image}")

    def persist_cli_credentials(self, url: str = "http://127.0.0.1:8000") -> str:
        """Persist the current API Key to ``~/.config/aenv/credentials`` for direct CLI calls."""

        key = self.key()
        target = Path(os.environ.get("XDG_CONFIG_HOME") or (Path.home() / ".config")) / "aenv" / "credentials"
        payload = f'url = "{url}"\napi_key = {json.dumps(key.decode("ascii"))}\n'
        if target.is_file() and target.read_text(encoding="utf-8") == payload:
            return "CLI 凭据已是最新"
        atomic_write(target, payload.encode(), 0o600)
        return f"已刷新 CLI 凭据 {target}"

    #: Vendor scripts overwrite these binaries; a running process makes cp fail with Text file busy.
    RUNTIME_BINARIES = ("/usr/local/bin/server", "/usr/local/bin/aenv")

    @classmethod
    def runtime_busy(cls) -> str:
        """Return runtime binary paths still executed by processes (empty string means none)."""

        wanted = set(cls.RUNTIME_BINARIES)
        try:
            entries = os.listdir("/proc")
        except OSError:
            return ""
        for name in entries:
            if not name.isdigit():
                continue
            try:
                target = os.readlink(f"/proc/{name}/exe")
            except OSError:
                continue
            if target.removesuffix(" (deleted)") in wanted:
                return target.removesuffix(" (deleted)")
        return ""

    def start_service(self, restart: bool = False) -> str:
        """Ensure aenv.service is active; ``restart=True`` forces one restart."""

        if self.is_active("aenv") and not restart:
            return "aenv 已在运行"
        action = "restart" if restart else "start"
        result = run(["systemctl", action, "aenv"], timeout=120)
        if result.returncode != 0:
            raise CliError(
                f"启动 aenv.service 失败: {(result.stdout or '').strip()[:200]}"
            )
        return "aenv 已重启" if restart else "aenv 已启动"

    def is_active(self, unit: str) -> bool:
        return run(["systemctl", "is-active", unit], timeout=30).stdout.strip() == "active"

    def stop_runtime_service(self, timeout: float = 30) -> str:
        """Stop aenv and wait until runtime binaries are free (vendor scripts ``cp`` over them)."""

        run(["systemctl", "stop", "aenv"], timeout=60)
        deadline = time.monotonic() + timeout
        busy = self.runtime_busy()
        while busy and time.monotonic() < deadline:
            time.sleep(1)
            busy = self.runtime_busy()
        if not busy:
            return "aenv 已停止，运行时二进制空闲"
        run(["pkill", "-TERM", "-f", "^/usr/local/bin/server"], timeout=30)
        time.sleep(2)
        busy = self.runtime_busy()
        if busy:
            run(["pkill", "-KILL", "-f", "^/usr/local/bin/server"], timeout=30)
            time.sleep(1)
            busy = self.runtime_busy()
        return "运行时二进制空闲" if not busy else f"仍被占用: {busy}"

    #: AgentENV config file (written under /var/lib/aenv/config).
    CONFIG = Path(os.environ.get("AENV_CONFIG_PATH") or "/var/lib/aenv/config/config.toml")

    def disable_unavailable_p2p(self) -> str:
        """Disable snapshot P2P without a scheduler endpoint; otherwise sandbox creation returns 500."""

        config = self.CONFIG
        if not config.is_file():
            return "未找到 config.toml，跳过 P2P 检查"
        text = config.read_text(encoding="utf-8")
        if "p2p_enabled = true" not in text:
            return "快照 P2P 未启用"
        if any(
            line.strip().startswith("scheduler_endpoint") and "=" in line
            for line in text.splitlines()
        ):
            return "配置了调度的 P2P 集群，保留启用"
        backup = config.with_name(config.name + ".bak-p2p")
        if not backup.exists():
            backup.write_text(text, encoding="utf-8")
        config.write_text(
            text.replace("p2p_enabled = true", "p2p_enabled = false"), encoding="utf-8"
        )
        run(["systemctl", "restart", "aenv"], timeout=180)
        self.health(runtime=True)
        return "已禁用快照 P2P（单机无 P2P 集群）"

    def with_credentials(self, args: list[str], *, timeout: int = 90) -> str:
        with tempfile.TemporaryDirectory(prefix="kasandbox-aenv-auth-") as temporary:
            credentials = Path(temporary) / "aenv/credentials"
            key = self.key().decode("ascii")
            data = json.dumps(key)
            atomic_write(
                credentials,
                f'url = "http://127.0.0.1:8000"\napi_key = {data}\n'.encode(),
                0o600,
            )
            result = run(
                ["env", f"XDG_CONFIG_HOME={temporary}", *args], timeout=timeout
            )
            if result.returncode:
                detail = (
                    result.stdout.strip().replace(key, "[已隐藏]")
                    if key
                    else result.stdout.strip()
                )
                if args[0] == CONTROL:
                    raise CliError(detail or f"{CONTROL} 执行失败")
                shown = " ".join(args[:2])
                if detail:
                    self.flow.runner.log(shown, detail)
                reason = f"\n{detail.splitlines()[-1][:500]}" if detail else ""
                raise CliError(f"AgentENV CLI 执行失败: {shown}{reason}")
            return result.stdout.strip()

    def service_args(self, unit: str) -> list[str]:
        pid = self.property(unit, "MainPID")
        if not pid.isdecimal() or int(pid) <= 1:
            raise CliError(f"{unit} 无运行进程，无法安全复用其启动配置")
        return [
            os.fsdecode(arg)
            for arg in (Path("/proc") / pid / "cmdline").read_bytes().split(b"\0")
            if arg
        ]

    def check_kubelet(self) -> str:
        _, flags = split_flags(
            self.service_args("kubelet")[1:], {"container-runtime-endpoint"}
        )
        endpoint = flags.get("container-runtime-endpoint")
        if not endpoint or not endpoint.startswith("unix:///"):
            raise CliError("无法从 kubelet 当前进程确认 Unix CRI endpoint")
        # kubelet may point at a missing mux socket; give an actionable hint instead of a raw crictl error.
        probe = run(["crictl", "--runtime-endpoint", endpoint, "version"], timeout=20)
        if probe.returncode:
            detail = "cri-multiplex 未运行或 socket 不存在" if "cri-multiplex.sock" in endpoint else "CRI 不可达"
            raise CliError(
                f"kubelet 的 CRI endpoint 无法连接（{endpoint}）：{detail}。"
                "请先执行 /opt/e2b-infra/k8s-deploy.sh cri-multiplex 并在维护窗口确认节点就绪"
                if "cri-multiplex.sock" in endpoint
                else f"kubelet 的 CRI endpoint 无法连接（{endpoint}），请检查 containerd 后重试"
            )
        return endpoint

    def mux_usable(self) -> bool:
        """Whether cri-multiplex can serve right now (unit + binary)."""

        return MUX_UNIT.is_file() and (E2B_DIR / "bin" / "cri-multiplex").is_file()

    def force_kubelet_containerd(self) -> str:
        """Point kubeadm flags back at containerd and restart kubelet."""

        text = KUBELET_FLAGS.read_text(encoding="utf-8")
        if "cri-multiplex.sock" not in text:
            return "containerd（无需修改）"
        backup = KUBELET_FLAGS.with_name(KUBELET_FLAGS.name + ".bak-kasandbox")
        if not backup.exists():
            backup.write_text(text, encoding="utf-8")
        KUBELET_FLAGS.write_text(
            text.replace(
                "unix:///run/cri-multiplex.sock",
                "unix:///run/containerd/containerd.sock",
            ),
            encoding="utf-8",
        )
        self.command(["systemctl", "daemon-reload"])
        self.command(["systemctl", "restart", "kubelet"])
        return "containerd"

    def managed_file(self, path: Path, payload: bytes) -> None:
        # Only create dedicated files; refuse if another deployment left a file with this name.
        files = self.changes.setdefault("files", {})
        expected = encode(payload)
        if path.is_symlink():
            raise CliError(f"拒绝写入符号链接: {path}")
        if path.exists():
            if files.get(str(path)) == expected == encode(path.read_bytes()):
                return
            raise CliError(f"发现已有或被更改的配置: {path}")
        files[str(path)] = expected
        self.flow.save()
        atomic_write(path, payload)

    def check_managed_files(self) -> None:
        for name, expected in self.changes.get("files", {}).items():
            path = Path(name)
            if path.is_symlink() or (
                path.exists() and encode(path.read_bytes()) != expected
            ):
                raise CliError(f"配置已被其他操作修改，请手动核对: {name}")

    def file_drifted(self, path: Path) -> bool:
        """Whether a recorded file is no longer the copy we wrote."""

        expected = self.changes.get("files", {}).get(str(path))
        if expected is None:
            return False
        if path.is_symlink() or not path.exists():
            return True
        return encode(path.read_bytes()) != expected

    def forget_drifted_files(self) -> list[str]:
        """Drop files taken over by other products from the record before uninstall (warn only)."""

        drifted: list[str] = []
        for name in list(self.changes.get("files", {})):
            if self.file_drifted(Path(name)):
                drifted.append(name)
        for name in drifted:
            self.changes.get("files", {}).pop(name, None)
            print(warning(f"已被其他操作接管，保留现状：{name}"))
        if drifted:
            self.flow.save()
        return drifted

    def remove_file(self, path: Path, *, keep_on_drift: bool = False) -> bool:
        """Delete a file written during installation; ``keep_on_drift`` keeps taken-over files."""

        files = self.changes.get("files", {})
        if str(path) not in files:
            return False
        if keep_on_drift and self.file_drifted(path):
            print(warning(f"已被其他操作接管，保留现状：{path}"))
            files.pop(str(path), None)
            return False
        self.check_managed_files()
        path.unlink(missing_ok=True)
        files.pop(str(path), None)
        return True

    def mux(self) -> tuple[str, Path]:
        endpoint = self.check_kubelet()
        loaded = self.property("cri-multiplex", "LoadState") != "not-found"
        owned_unit = str(MUX_UNIT) in self.changes.get("files", {})
        if loaded:
            args = self.service_args("cri-multiplex")
            if self.property("cri-multiplex", "NeedDaemonReload") == "yes":
                raise CliError("cri-multiplex 有未加载配置，请先核对现有变更")
            effective = self.property("cri-multiplex", "ExecStart")
            if f"argv[]={' '.join(args)} ;" not in effective:
                raise CliError("cri-multiplex 的运行参数和 systemd 配置不一致")
        else:
            if endpoint == MUX:
                raise CliError("kubelet 已指向 mux，但对应服务无法识别")
            args = [
                str(E2B_DIR / "bin/cri-multiplex"),
                f"--socket={MUX.removeprefix('unix://')}",
                f"--containerd-socket={endpoint.removeprefix('unix://')}",
                f"--state-dir={STATE_DIR}",
            ]
        self.check_mux_binary(args[0])
        remaining, prior = split_flags(
            args, {"agentenv-enabled", "agentenv-runtime-address"}
        )
        _, addresses = split_flags(remaining, {"socket", "state-dir"})
        mux_endpoint = "unix://" + addresses.get("socket", MUX.removeprefix("unix://"))
        state = Path(addresses.get("state-dir", STATE_DIR)) / "state.json"
        if not state.is_absolute() or not mux_endpoint.startswith("unix:///"):
            raise CliError("cri-multiplex 的 socket 和 state-dir 需要绝对路径")
        self.flow.remember("mux_endpoint", mux_endpoint)
        if (
            prior.get("agentenv-enabled") == "true"
            and prior.get("agentenv-runtime-address") == RUNTIME
        ):
            self.command(["crictl", "--runtime-endpoint", mux_endpoint, "info"])
            return mux_endpoint, state
        append = ["--agentenv-enabled=true", f"--agentenv-runtime-address={RUNTIME}"]
        effective_start = systemd_arguments([*remaining, *append])
        if not loaded:
            unit = (
                "[Unit]\nDescription=KASandbox CRI multiplexer\nAfter=containerd.service aenv.service\n"
                f"[Service]\nExecStart={effective_start}\nRestart=on-failure\n"
                "[Install]\nWantedBy=multi-user.target\n"
            )
            self.managed_file(MUX_UNIT, unit.encode())
        elif not owned_unit:
            self.managed_file(
                MUX_DROPIN,
                f"[Service]\nExecStart=\nExecStart={effective_start}\n".encode(),
            )
        self.command(["systemctl", "daemon-reload"])
        if not loaded:
            self.command(["systemctl", "enable", "cri-multiplex"])
        self.command(["systemctl", "restart", "cri-multiplex"])
        self.wait_cri(mux_endpoint)
        if not all(arg in self.service_args("cri-multiplex") for arg in append):
            raise CliError("AgentENV mux 参数未生效，请检查更高优先级的 drop-in")
        return mux_endpoint, state

    def check_mux_binary(self, binary: str) -> None:
        if not Path(binary).is_absolute():
            raise CliError("cri-multiplex 启动命令缺少绝对二进制路径")
        help_text = self.command([binary, "--help"])
        if not all(
            flag in help_text
            for flag in ("agentenv-enabled", "agentenv-runtime-address")
        ):
            raise CliError("当前 cri-multiplex 不支持 AgentENV")
        # First release accepts only builds with the AgentENV-specific absolute log path.
        with (
            Path(binary).open("rb") as executable,
            mmap.mmap(executable.fileno(), 0, access=mmap.ACCESS_READ) as data,
        ):
            if data.find(b"/var/log/agentenv/containers") < 0:
                raise CliError("cri-multiplex 缺少 AgentENV 容器日志路径修复")

    def wait_cri(self, endpoint: str) -> None:
        deadline = time.monotonic() + 45
        args = ["crictl", "--runtime-endpoint", endpoint, "info"]
        while time.monotonic() < deadline:
            if run(args, timeout=8).returncode == 0:
                return
            time.sleep(1)
        raise CliError(f"CRI 未就绪: {endpoint}")

    def kubelet(self, endpoint: str) -> None:
        previous = self.check_kubelet()
        if previous == endpoint:
            return
        if previous != CONTAINERD:
            raise CliError(f"拒绝自动切换已有的自定义 kubelet endpoint: {previous}")
        flags = KUBELET_FLAGS.read_text(encoding="utf-8")
        env_files = self.property("kubelet", "EnvironmentFiles")
        match = re.fullmatch(r'KUBELET_KUBEADM_ARGS="([^"\n]+)"\s*', flags)
        pattern = r"(?<!\S)--container-runtime-endpoint(?:=|\s+)unix:///run/containerd/containerd\.sock(?=\s|$)"
        if not match or str(KUBELET_FLAGS) not in env_files:
            raise CliError("kubelet endpoint 切换仅支持标准 kubeadm flags 文件")
        updated, count = re.subn(
            pattern, f"--container-runtime-endpoint={endpoint}", match[1]
        )
        if count != 1:
            raise CliError("无法唯一定位 kubeadm 文件内的旧 CRI endpoint")
        _, endpoints = split_flags(
            shlex.split(match[1]), {"container-runtime-endpoint"}
        )
        if endpoints.get("container-runtime-endpoint") != previous:
            raise CliError("kubeadm flags 与 kubelet 实际运行参数不一致")
        self.flow.remember("previous_endpoint", previous)
        self.managed_file(
            KUBELET_OVERRIDE, f'KUBELET_KUBEADM_ARGS="{updated}"\n'.encode()
        )
        self.managed_file(
            KUBELET_DROPIN, f"[Service]\nEnvironmentFile={KUBELET_OVERRIDE}\n".encode()
        )
        self.command(["systemctl", "daemon-reload"])
        self.command(["systemctl", "restart", "kubelet"])
        if self.check_kubelet() != endpoint:
            raise CliError("kubelet 切换后没有使用预期 CRI endpoint")

    def restore_cri(self) -> None:
        """Roll CRI integration back to its pre-install form, keeping files changed by others."""

        files = self.changes.get("files", {})
        kubelet_changed = False
        if str(KUBELET_DROPIN) in files:
            if self.file_drifted(KUBELET_DROPIN):
                print(warning(f"已被其他操作接管，保留现状: {KUBELET_DROPIN}"))
                files.pop(str(KUBELET_DROPIN), None)
            else:
                self.remove_file(KUBELET_DROPIN)
                self.remove_file(KUBELET_OVERRIDE, keep_on_drift=True)
                kubelet_changed = True
        if kubelet_changed:
            self.command(["systemctl", "daemon-reload"])
            self.command(["systemctl", "restart", "kubelet"])
            expected = self.changes["previous_endpoint"]
            actual = self.check_kubelet()
            if actual != expected:
                # Don't restore a mux endpoint if mux is gone; the node would go NotReady.
                if "cri-multiplex.sock" in expected and not self.mux_usable():
                    note = self.force_kubelet_containerd()
                    print(warning(f"原 endpoint 已不可用，改为 {note}"))
                else:
                    raise CliError("kubelet 未回到原 endpoint")

        if str(MUX_UNIT) in files:
            if self.file_drifted(MUX_UNIT):
                # Unit rewritten by E2B or similar; stopping it would stop another product's runtime.
                print(warning(f"已被其他操作接管，保留现状：{MUX_UNIT}"))
                files.pop(str(MUX_UNIT), None)
            else:
                if MUX_UNIT.exists():
                    self.command(["systemctl", "disable", "--now", "cri-multiplex"])
                self.remove_file(MUX_UNIT)
                self.command(["systemctl", "daemon-reload"])
        elif self.remove_file(MUX_DROPIN, keep_on_drift=True):
            self.command(["systemctl", "daemon-reload"])
            if self.mux_usable():
                self.command(["systemctl", "restart", "cri-multiplex"])
                if self.changes.get("mux_endpoint"):
                    self.wait_cri(self.changes["mux_endpoint"])
            else:
                # Mux binary is gone: restarting would crash-loop and CRI wait would time out.
                print(warning("cri-multiplex 不可用，缺少单元或二进制，跳过重启与等待"))
                if "cri-multiplex.sock" in self.check_kubelet():
                    print(warning(f"kubelet 仍指向 mux，改为 {self.force_kubelet_containerd()}"))

