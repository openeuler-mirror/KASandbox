"""Harbor deployment helpers shared by the KASandbox and E2B installers.

``HarborDeployer`` owns everything Harbor related: certificate discovery,
ping/health checks, installing Harbor from the offline bundle, starting its
compose project, project creation and Docker registry login.  It is composed
into the product install runs instead of being faked with ``object.__new__``.
"""

from __future__ import annotations

import os
import re
import shutil
import ssl
import time
from enum import Enum
from pathlib import Path
from urllib.parse import quote

from ..core import http
from ..core.env import local_addresses, read_env_file
from ..core.errors import CliError, CommandTimeout
from ..core.exec import run
from ..core.fs import atomic_write_bytes
from ..core.http import basic_auth_header
from ..core.k8s import local_k8s_node
from ..core.paths import (
    E2B_DIR,
    E2B_ENV,
    E2B_HARBOR_COMPOSE,
    HARBOR_HTTP_PORT,
    HARBOR_HTTPS_PORT,
)
from ..engine.harbor_registry import docker_login_host, sync_host_trust
from ..translations import tr

_LOOPBACK_HOSTS = {"127.0.0.1", "::1", "localhost"}


class HarborState(str, Enum):
    """Result of :meth:`HarborDeployer.ensure_harbor_running`."""

    #: A local Harbor (with compose config) is already answering.
    RUNNING = "RUNNING"
    #: This call started the local Harbor compose project and it now answers.
    STARTED = "STARTED"
    #: A user-configured (or manually deployed) Harbor is reachable; leave it alone.
    EXTERNAL = "EXTERNAL"
    #: No local compose project and no reachable Harbor: the caller may install one.
    NOT_DEPLOYED = "NOT_DEPLOYED"

    def __str__(self) -> str:  # pragma: no cover - display helper
        return self.value


def host_of(raw: str) -> str:
    """Return the ``host:port`` part of a URL / registry reference."""

    text = (raw or "").strip()
    if "://" in text:
        text = text.split("://", 1)[1]
    return text.split("/", 1)[0]


def hostname_of(hostport: str) -> str:
    """Return the host part (IPv6 brackets removed) of ``host:port``."""

    text = (hostport or "").strip()
    if text.startswith("["):
        return text[1:].split("]", 1)[0]
    if text.count(":") == 1:
        return text.split(":", 1)[0]
    return text


def harbor_ca_file(values: dict[str, str] | None = None) -> Path | None:
    """Return the Harbor CA certificate file when it is available locally.

    Only the certificate installed with Harbor (or configured through
    ``HARBOR_CERTS_DIR``) is trusted.  A certificate scraped from an
    unverified TLS handshake is never written into a trust store.
    """

    if values is None:
        values = read_env_file(E2B_ENV) if E2B_ENV.is_file() else {}
    certs_dir = (values.get("HARBOR_CERTS_DIR") or "").strip()
    candidates: list[Path] = []
    if certs_dir:
        candidates.append(Path(certs_dir) / "harbor.crt")
    candidates.append(Path("/etc/harbor/certs/harbor.crt"))
    for candidate in candidates:
        if candidate.is_file():
            return candidate
    return None


def harbor_ping_ok(
    base: str,
    *,
    timeout: int = 3,
    ca_file: str | Path | None | object = ...,
) -> bool:
    """Return True only for an HTTP 200 from Harbor's ping endpoint.

    ``502`` means the container is still starting.  Requests never use the
    caller's HTTP proxy and the TLS connection validates the Harbor CA when
    one is available.
    """

    if ca_file is ...:
        ca_file = harbor_ca_file()
    try:
        status, _body = http.request(
            "GET",
            f"{base.rstrip('/')}/api/v2.0/ping",
            timeout=timeout,
            ca_file=ca_file if isinstance(ca_file, (str, Path)) else None,
        )
    except (CliError, OSError, ValueError):
        return False
    return status == 200


def certificate_hosts(host: str, port: str) -> set[str]:
    """Return IP / DNS names from the certificate offered at ``host:port``.

    The certificate is only inspected for SAN names (to pick a local address
    Docker can use); it is never trusted or written as a CA here.
    """

    try:
        pem = ssl.get_server_certificate((host, int(port)), timeout=5)
    except (OSError, ValueError, ssl.SSLError):
        return set()
    try:
        result = run(
            ["openssl", "x509", "-noout", "-text"],
            input=pem,
            timeout=10,
            merge_stderr=False,
        )
    except (OSError, CliError):
        return set()
    if result.returncode != 0 or not result.stdout:
        return set()
    text = result.stdout
    ips = set(re.findall(r"IP Address:([0-9.]+)", text))
    names = set(re.findall(r"DNS:([^,\s]+)", text))
    return ips | names


def registry_host_for_docker(configured: str, cert_names: set[str], port: str) -> str:
    """Docker treats 127.0.0.0/8 as plaintext, so use a non-loopback address for HTTPS login."""

    raw = (configured or "").strip()
    host = host_of(raw)
    name = hostname_of(host)
    if name and name not in _LOOPBACK_HOSTS:
        return host if ":" in host else f"{host}:{port}"
    addresses = sorted(
        item
        for item in cert_names
        if re.fullmatch(r"\d+\.\d+\.\d+\.\d+", item) and item not in _LOOPBACK_HOSTS
    )
    if not addresses:
        raise CliError(
            tr(
                "Harbor 证书没有可用的非回环地址，无法登录 HTTPS 仓库",
                "Harbor certificate has no non-loopback address; cannot log in to the HTTPS registry",
            )
        )
    return f"{addresses[0]}:{port}"


class HarborDeployer:
    """Harbor installation, startup, certificate and login operations."""

    #: Docker's per-registry CA directory (overridable in tests).
    docker_certs_dir = Path("/etc/docker/certs.d")

    def __init__(
        self,
        runner,
        bundle: Path,
        *,
        env_path: Path = E2B_ENV,
        compose: Path = E2B_HARBOR_COMPOSE,
    ) -> None:
        self.runner = runner
        self.bundle = Path(bundle)
        self.env_path = Path(env_path)
        self.compose = Path(compose)

    # -- configuration helpers -------------------------------------------------

    def values(self) -> dict[str, str]:
        return read_env_file(self.env_path) if self.env_path.is_file() else {}

    def is_external(self, host: str | None = None, values: dict[str, str] | None = None) -> bool:
        """Whether *host* (or the configured ``HARBOR_HOST``) is not this node."""

        if values is None:
            values = self.values()
        raw = host if host is not None else values.get("HARBOR_HOST", "")
        hostport = host_of(raw)
        if not hostport or "$" in hostport or hostport.startswith(":"):
            return False
        name = hostname_of(hostport)
        if not name or name in _LOOPBACK_HOSTS:
            return False
        try:
            if name in local_addresses():
                return False
        except Exception:
            # Address discovery is best effort; fall back to SERVER_IP below.
            pass
        server_ip = (values.get("SERVER_IP") or "").strip()
        if server_ip and name == hostname_of(host_of(server_ip)):
            return False
        return True

    def ca_file_for(self, host_or_url: str, values: dict[str, str] | None = None) -> Path | None:
        """CA file for this Harbor endpoint, or ``None`` to use system trust."""

        if values is None:
            values = self.values()
        if self.is_external(host_or_url, values):
            # The default .env points HARBOR_CERTS_DIR at the *local* Harbor CA.
            # An external Harbor uses the system trust store (or a CA the
            # operator installed there), not the local self-signed certificate.
            return None
        return harbor_ca_file(values)

    # -- endpoint --------------------------------------------------------------

    def _harbor_endpoint(self) -> tuple[str, str, str, str]:
        """Return (API base URL, username, password, project) for the K8S HTTPS Harbor."""

        values = self.values()
        host = host_of((values.get("HARBOR_HOST") or "").strip())
        if not host or host.startswith(":") or "$" in host:
            node_ip = local_k8s_node().get("address", "")
            _server_ip, host = self.resolve_harbor_address(values, node_ip)
        user = values.get("HARBOR_USERNAME") or "admin"
        password = values.get("HARBOR_PASSWORD", "")
        project = (
            values.get("REGISTRY_PROJECT")
            or values.get("HARBOR_PROJECT")
            or "e2b-orchestration"
        )
        return f"https://{host}/api/v2.0", user, password, project

    def ping_ok(self, base: str | None = None, *, timeout: int = 5) -> bool:
        """Ping Harbor at *base* (the API host root) with CA validation."""

        values = self.values()
        if base is None:
            api, _user, _password, _project = self._harbor_endpoint()
            base = api.split("/api/")[0]
        return harbor_ping_ok(base, timeout=timeout, ca_file=self.ca_file_for(base, values))

    def reachable(self) -> bool:
        return self.ping_ok(timeout=5)

    def _harbor_reachable(self) -> bool:
        return self.reachable()

    # -- certificate SAN / address resolution ----------------------------------

    def _harbor_cert_hosts(self, port: str, node_ip: str) -> set[str]:
        """Return usable IP/DNS names from the Harbor certificate SAN.

        Probe the configured Harbor host, the node address and loopback.  The
        configured (possibly external) address is never replaced based on what
        this probe returns.
        """

        raw = (self.values().get("HARBOR_HOST") or "").strip()
        configured = ""
        if raw and "$" not in raw and not raw.startswith(":"):
            configured = hostname_of(host_of(raw))
        targets: list[str] = []
        for candidate in (node_ip, configured, "127.0.0.1"):
            if candidate and candidate not in targets:
                targets.append(candidate)
        try:
            for address in sorted(local_addresses()):
                if address not in targets and address not in ("::1", "localhost"):
                    targets.append(address)
        except Exception:
            pass
        for candidate in targets:
            names = certificate_hosts(candidate, port)
            if names:
                return names
        return set()

    def resolve_harbor_address(self, values: dict[str, str], node_ip: str) -> tuple[str, str]:
        """Determine (SERVER_IP, HARBOR_HOST).

        A reachable user-configured ``HARBOR_HOST`` is preserved exactly,
        including an external Harbor.  Only a local / unset Harbor falls back
        to the certificate SAN or node address.
        """

        port = (values.get("HARBOR_HTTPS_PORT") or "").strip() or str(HARBOR_HTTPS_PORT)
        raw_host = (values.get("HARBOR_HOST") or "").strip()
        configured = host_of(raw_host)
        if configured and "$" not in configured and not configured.startswith(":"):
            if self.is_external(configured, values) or self.ping_ok(
                f"https://{configured}"
            ):
                server_ip = (node_ip or values.get("SERVER_IP") or "").strip()
                if server_ip in _LOOPBACK_HOSTS and node_ip:
                    server_ip = node_ip
                return server_ip, configured

        candidates: list[str] = []
        for raw in (values.get("SERVER_IP", ""), raw_host):
            host = hostname_of(host_of(raw))
            if host and "$" not in host and host not in candidates:
                candidates.append(host)
        if node_ip and node_ip not in candidates:
            candidates.append(node_ip)
        try:
            for address in sorted(local_addresses()):
                if address not in candidates and address not in ("::1", "localhost"):
                    candidates.append(address)
        except Exception:
            pass

        valid = self._harbor_cert_hosts(port, node_ip)
        reachable = [c for c in candidates if c not in _LOOPBACK_HOSTS]
        chosen = next((c for c in reachable if c in valid), None)
        if chosen is None:
            chosen = next((c for c in candidates if c in valid), None)
        if chosen is None:
            # Certificate unreadable (Harbor down or not self-signed): fall back to config or node IP.
            chosen = candidates[0] if candidates else node_ip
            print(
                tr(
                    f"无法读取 Harbor 证书 SAN，沿用地址 {chosen}",
                    f"Cannot read the Harbor certificate SAN; keeping address {chosen}",
                )
            )
        return chosen, f"{chosen}:{port}"

    def docker_host(self, values: dict[str, str] | None = None, node_ip: str = "") -> str:
        """Registry host Docker should log in to / push to."""

        if values is None:
            values = self.values()
        configured = (values.get("HARBOR_HOST") or "").strip()
        port = (values.get("HARBOR_HTTPS_PORT") or "").strip() or str(HARBOR_HTTPS_PORT)
        if (
            configured
            and "$" not in configured
            and not configured.startswith(":")
            and self.is_external(configured, values)
        ):
            return host_of(configured)
        return registry_host_for_docker(
            configured, self._harbor_cert_hosts(port, node_ip), port
        )

    # -- certificate / trust ----------------------------------------------------

    def _harbor_trust_note(self) -> tuple[str, str] | None:
        """Refresh system/containerd/Docker trust after Harbor cert changes (best effort)."""

        try:
            changed = sync_host_trust()
        except (CliError, OSError, ValueError):
            return None
        if not changed:
            return None
        return ("Harbor CA", tr(f"已刷新 {len(changed)} 项", f"refreshed {len(changed)} items"))

    def _ensure_registry_reachable(self, host: str) -> None:
        """Copy the locally trusted Harbor CA into Docker's certs.d for *host*.

        No address is added to ``lo``: a foreign Harbor IP stays an external
        registry.  The CA comes from the installed Harbor certificate file,
        never from an unverified TLS handshake.
        """

        values = self.values()
        if self.is_external(host, values):
            return
        ca_file = harbor_ca_file(values)
        if ca_file is None:
            return
        destination = self.docker_certs_dir / host
        target = destination / "ca.crt"
        try:
            payload = ca_file.read_bytes()
            if target.is_file() and target.read_bytes() == payload:
                return
            destination.mkdir(parents=True, exist_ok=True)
            atomic_write_bytes(target, payload, 0o644)
        except OSError as exc:
            raise CliError(
                tr(
                    f"写入 Docker Harbor CA 失败（{target}）: {exc}",
                    f"Failed to write the Docker Harbor CA ({target}): {exc}",
                )
            ) from exc

    # -- Docker login ------------------------------------------------------------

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

    def docker_login(self, values: dict[str, str] | None = None) -> None:
        """Log Docker in to Harbor; delegates the Docker call to the shared helper."""

        if values is None:
            values = self.values()
        host = values.get("HARBOR_HOST", "")
        username = values.get("HARBOR_USERNAME", "")
        password = values.get("HARBOR_PASSWORD", "")
        if not host or not username or not password:
            return
        if hostname_of(host_of(host)) in _LOOPBACK_HOSTS:
            port = values.get("HARBOR_HTTPS_PORT") or str(HARBOR_HTTPS_PORT)
            host = registry_host_for_docker(host, self._harbor_cert_hosts(port, ""), port)
            self._ensure_registry_reachable(host)
        command = f"docker login {host} --username {username} --password-stdin"
        try:
            # The shared helper uses --password-stdin and never puts the password in argv.
            docker_login_host(host, username, password, timeout=60)
        except CommandTimeout as exc:
            self.runner.log(command, str(exc))
            raise CliError(
                tr(
                    f"Harbor 登录超时（docker login {host}）",
                    f"Harbor login timed out (docker login {host})",
                )
                + self._docker_login_proxy_hint("i/o timeout")
            ) from exc
        except CliError as exc:
            detail = str(exc)
            self.runner.log(command, detail)
            raise CliError(
                tr(f"Harbor 登录失败: {detail}", f"Harbor login failed: {detail}")
                + self._docker_login_proxy_hint(detail)
            ) from exc
        self.runner.log(command, "Login Succeeded")

    # -- Harbor install from the offline bundle ---------------------------------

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
        target = workdir / "harbor.yml"
        target.write_text("".join(lines), encoding="utf-8")
        try:
            os.chmod(target, 0o600)
        except OSError:
            pass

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

    def _require_docker_for_harbor(self, bundle: Path | None = None) -> None:
        """Check docker and docker-compose (v2) versions before Harbor install or start."""

        from ..core.bundle_compat import load_bundle_compat, version_at_least

        compat = load_bundle_compat(bundle or self.bundle)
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
        if self.ping_ok(base):
            notes = [("Harbor", "已在运行，跳过安装")]
            trust = self._harbor_trust_note()
            if trust:
                notes.append(trust)
            return notes
        snapshot = self.values()
        if self.is_external(snapshot.get("HARBOR_HOST", ""), snapshot):
            # Installing a local Harbor cannot make the user's external HARBOR_HOST
            # reachable; preserve the configuration and report the failure.
            raise CliError(
                tr(
                    f"配置的外部 Harbor 不可达：{base}；不会用本机 Harbor 覆盖外部地址",
                    f"Configured external Harbor is unreachable: {base}; "
                    "a local Harbor will not overwrite the external address",
                )
            )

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
        values = read_env_file(self.env_path) if self.env_path.is_file() else {}
        server_ip = (values.get("SERVER_IP") or "").strip() or local_k8s_node().get("address", "")
        https_port = (
            (values.get("HARBOR_HTTPS_PORT") or "").strip()
            or str(HARBOR_HTTPS_PORT)
        )
        http_port = (
            (values.get("HARBOR_HTTP_PORT") or "").strip()
            or str(HARBOR_HTTP_PORT)
        )
        data_dir = (values.get("HARBOR_DATA_DIR") or "").strip() or "/data"
        certs_dir = Path((values.get("HARBOR_CERTS_DIR") or "").strip() or "/etc/harbor/certs")
        if not server_ip:
            raise CliError("无法确定 SERVER_IP，Harbor 的 hostname 需要它（先配置 .env）")

        workdir = E2B_DIR
        target = workdir / "harbor"
        if not (target / "install.sh").is_file():
            self.runner.run(
                ["tar", "-xzf", str(installer), "-C", str(workdir)], timeout=1800
            )
        if not (target / "install.sh").is_file():
            raise CliError(f"Harbor 安装包解压后缺少 install.sh: {target}")

        self._harbor_yaml(target, server_ip, https_port, data_dir, certs_dir, http_port)
        certs = self._ensure_harbor_certs(target, server_ip, certs_dir)

        compose = "docker compose" if shutil.which("docker") else "docker-compose"
        self.runner.run(["bash", "-c", f"cd {target} && ./install.sh"], timeout=1800)
        deadline = time.monotonic() + 300
        while time.monotonic() < deadline:
            if self.ping_ok(base):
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

    # -- runtime state -----------------------------------------------------------

    def ensure_harbor_running(self) -> HarborState:
        """Return the Harbor state; start local compose or report NOT_DEPLOYED.

        A reachable user-configured external Harbor is returned as ``EXTERNAL``
        and is never replaced by a local installation.  When no compose
        project exists and Harbor is not reachable the caller gets
        ``NOT_DEPLOYED`` so it can install Harbor from the bundle.
        """

        values = self.values()
        configured = (values.get("HARBOR_HOST") or "").strip()
        api, _user, _password, _project = self._harbor_endpoint()
        base = api.split("/api/")[0]
        reachable = self.ping_ok(base)
        if self.is_external(configured, values):
            if reachable:
                return HarborState.EXTERNAL
            raise CliError(
                tr(
                    f"配置的外部 Harbor 不可达：{base}（/api/v2.0/ping 未返回 200）；"
                    "请检查 HARBOR_HOST / 网络或证书后重试",
                    f"Configured external Harbor is unreachable: {base} "
                    "(/api/v2.0/ping did not return 200); check HARBOR_HOST, network and certificates",
                )
            )
        if reachable:
            return HarborState.RUNNING if self.compose.is_file() else HarborState.EXTERNAL
        if not self.compose.is_file():
            return HarborState.NOT_DEPLOYED
        self._require_docker_for_harbor(self.bundle)
        binary = shutil.which("docker-compose") or shutil.which("docker")
        if not binary:
            raise CliError("Harbor 未运行且缺少 docker-compose")
        if Path(binary).name == "docker":
            args = [binary, "compose", "-f", str(self.compose), "up", "-d"]
        else:
            args = [binary, "-f", str(self.compose), "up", "-d"]
        self.runner.run(args, timeout=600, cwd=self.compose.parent)
        deadline = time.monotonic() + 180
        while time.monotonic() < deadline:
            if self.ping_ok(base):
                return HarborState.STARTED
            time.sleep(3)
        raise CliError("Harbor 启动后 180s 仍不可访问")

    def _ensure_harbor_ready(self) -> HarborState:
        """Ensure Harbor is running; install it from the bundle only when NOT_DEPLOYED."""

        state = self.ensure_harbor_running()
        if state is HarborState.NOT_DEPLOYED:
            # Old KASandbox installs may not have Harbor yet; install it once here.
            print(
                tr(
                    "Harbor 未部署，按离线包补装",
                    "Harbor is not deployed; installing it from the offline bundle",
                )
            )
            self.install_harbor_from_bundle()
            state = self.ensure_harbor_running()
        if not self.reachable():
            raise CliError("Harbor 不可达（/api/v2.0/ping 未返回 200）")
        return state

    def start_harbor(self) -> list[tuple[str, str]]:
        """Confirm Harbor is up, refresh CA trust, then report the endpoint."""

        state = self._ensure_harbor_ready()
        api, _user, _password, _project = self._harbor_endpoint()
        notes = [
            ("Harbor", str(state.value)),
            ("访问地址", api.split("/api/")[0].split("://")[-1]),
            ("健康检查", "HTTP 200"),
        ]
        trust = self._harbor_trust_note()
        if trust:
            notes.append(trust)
        return notes

    # -- project management ------------------------------------------------------

    def _harbor_project_exists(self) -> bool:
        """Whether Harbor GET /projects/<name> returns 200 with a project ``name``."""

        api, user, password, project = self._harbor_endpoint()
        try:
            status, body = http.request(
                "GET",
                f"{api}/projects/{quote(project, safe='')}",
                headers=basic_auth_header(user, password),
                timeout=30,
                ca_file=self.ca_file_for(api),
            )
        except (CliError, OSError, ValueError):
            return False
        return status == 200 and '"name"' in body

    def ensure_harbor_project(self) -> list[tuple[str, str]]:
        """Create the Harbor project if it is missing (HTTPS, credentials in headers)."""

        state = self._ensure_harbor_ready()
        api, user, password, project = self._harbor_endpoint()
        endpoint_note = api.split("/api/")[0].split("://")[-1]
        if self._harbor_project_exists():
            return [
                ("Harbor", f"{endpoint_note}，{state.value}"),
                ("项目", f"{project}，已存在"),
            ]

        try:
            status, body = http.request(
                "POST",
                f"{api}/projects",
                headers=basic_auth_header(user, password),
                json_body={"project_name": project, "public": True},
                timeout=60,
                ca_file=self.ca_file_for(api),
            )
        except (CliError, OSError, ValueError) as exc:
            raise CliError(f"创建 Harbor 项目 {project} 失败: {exc}") from exc
        body = (body or "").strip()
        # Harbor returns 409 CONFLICT when the project already exists.
        if status == 409 or "CONFLICT" in body:
            state_text = "已存在"
        elif status in (200, 201) or self._harbor_project_exists():
            state_text = "已创建"
        else:
            raise CliError(f"创建 Harbor 项目 {project} 失败: HTTP {status} {body[:200]}")
        return [
            ("Harbor", endpoint_note),
            ("项目", f"{project}，{state_text}"),
        ]
