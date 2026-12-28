"""Shared Harbor helpers for template and Harbor management."""

from __future__ import annotations

import re
import time
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import quote

from ..core import http
from ..core.env import read_env_file
from ..core.errors import CliError
from ..core.exec import CommandRunner, run
from ..core.fs import atomic_write, atomic_write_bytes
from ..core.http import basic_auth_header
from ..core.k8s import local_k8s_node
from ..core.paths import E2B_ENV, HARBOR_HTTPS_PORT
from ..translations import tr

_LOOPBACK = frozenset({"127.0.0.1", "localhost", "::1", "0.0.0.0"})
#: The installation flow stores Harbor data under ``/data`` (see ``build.sh``).
_DEFAULT_HARBOR_DATA_DIR = "/data"
#: PEM certificates written to runtime trust stores are world-readable.
_CERT_MODE = 0o644


def _registry_host_for_docker(configured: str, cert_names: set[str], port: str) -> str:
    """Pick a non-loopback registry host so Docker can log in over HTTPS."""

    raw = (configured or "").strip()
    host = raw.split("/")[0]
    name = host.split(":")[0]
    if name and name not in _LOOPBACK:
        return host if ":" in host else f"{host}:{port}"
    addresses = sorted(
        item
        for item in cert_names
        if re.fullmatch(r"\d+\.\d+\.\d+\.\d+", item) and item not in _LOOPBACK
    )
    if not addresses:
        raise CliError(
            tr(
                "Harbor 证书没有可用的非回环地址，无法登录 HTTPS 仓库",
                "Harbor certificate has no non-loopback address; cannot log in to the HTTPS registry",
            )
        )
    return f"{addresses[0]}:{port}"


@dataclass(frozen=True)
class HarborEndpoint:
    api: str
    host: str
    user: str
    password: str
    project: str
    #: CA certificate used to verify the self-signed Harbor HTTPS endpoint.
    ca_file: str = ""

    @property
    def registry(self) -> str:
        return f"{self.host}/{self.project}"


def harbor_available() -> bool:
    return E2B_ENV.is_file()


_ENDPOINT_CACHE: tuple[float, "HarborEndpoint"] | None = None


def load_harbor_endpoint(*, use_cache: bool = True) -> HarborEndpoint:
    global _ENDPOINT_CACHE
    if use_cache and _ENDPOINT_CACHE and time.monotonic() - _ENDPOINT_CACHE[0] < 60:
        return _ENDPOINT_CACHE[1]
    endpoint = _load_harbor_endpoint_uncached()
    _ENDPOINT_CACHE = (time.monotonic(), endpoint)
    return endpoint


def _harbor_cert_candidates(values: dict[str, str]) -> list[Path]:
    """Candidate paths of the Harbor server/CA certificate."""

    data_dir = (values.get("HARBOR_DATA_DIR") or "").strip() or _DEFAULT_HARBOR_DATA_DIR
    certs_dir = (values.get("HARBOR_CERTS_DIR") or "").strip()
    candidates = [Path(data_dir) / "secret" / "cert" / "server.crt"]
    if certs_dir:
        candidates.append(Path(certs_dir) / "harbor.crt")
    candidates.append(Path("/etc/harbor/certs/harbor.crt"))
    return candidates


def _harbor_cert_file(values: dict[str, str]) -> Path | None:
    """Return the first existing Harbor certificate file, if any."""

    for candidate in _harbor_cert_candidates(values):
        if candidate.is_file():
            return candidate
    return None


def _harbor_ca_file(values: dict[str, str]) -> str:
    """Return the CA file for urllib verification.

    An existing but unreadable certificate is an error: silently falling back
    to an unverified TLS context would defeat certificate validation.  When no
    Harbor certificate exists we return ``""`` so the system trust store is
    used (and a self-signed Harbor will fail loudly rather than trust anything).
    """

    for candidate in _harbor_cert_candidates(values):
        try:
            with candidate.open("rb") as handle:
                handle.read(1)
        except FileNotFoundError:
            continue
        except OSError as exc:
            raise CliError(
                tr(
                    f"无法读取 Harbor CA 证书 {candidate}: {exc}",
                    f"Cannot read Harbor CA certificate {candidate}: {exc}",
                )
            ) from exc
        return str(candidate)
    return ""


def _certificate_sans(cert: Path) -> set[str]:
    """Parse DNS names and IP addresses from ``openssl x509 -ext subjectAltName``."""

    try:
        result = run(
            [
                "openssl",
                "x509",
                "-in",
                str(cert),
                "-noout",
                "-ext",
                "subjectAltName",
            ],
            timeout=10,
            merge_stderr=False,
        )
    except (OSError, CliError):
        return set()
    if result.returncode != 0:
        return set()
    return set(re.findall(r"(?:DNS|IP Address):\s*([^\s,]+)", result.stdout or ""))


def _load_harbor_endpoint_uncached() -> HarborEndpoint:
    if not E2B_ENV.is_file():
        raise CliError(
            tr(
                f"缺少 Harbor 配置: {E2B_ENV}",
                f"Missing Harbor configuration: {E2B_ENV}",
            )
        )
    values = read_env_file(E2B_ENV)
    port = values.get("HARBOR_HTTPS_PORT") or str(HARBOR_HTTPS_PORT)
    host = (values.get("HARBOR_HOST") or "").strip()
    # Only resolve the node address when needed; kubectl can take seconds.
    need_node = not host or host.startswith(":") or "$" in host
    node_ip = local_k8s_node().get("address", "") if need_node else ""
    if not host or host.startswith(":") or "$" in host:
        server = (values.get("SERVER_IP") or node_ip or "").strip()
        if not server:
            raise CliError(
                tr(
                    "无法解析 Harbor 地址（HARBOR_HOST 与 SERVER_IP 都为空）",
                    "Cannot resolve the Harbor address (HARBOR_HOST and SERVER_IP are empty)",
                )
            )
        host = f"{server}:{port}" if ":" not in server else server
    cert_names = {node_ip, "harbor", "localhost", "127.0.0.1"}
    cert_names.update(
        item.strip()
        for item in (values.get("HARBOR_CERT_SANS") or "").split(",")
        if item.strip()
    )
    # Resolve the CA before contacting Harbor: an unreadable existing cert is
    # an error, and urllib must never silently fall back to no verification.
    ca_file = _harbor_ca_file(values)
    # SAN entries come from the actual certificate (the PEM body does not
    # contain human-readable "IP Address:" markers).
    cert = _harbor_cert_file(values)
    if cert is not None:
        cert_names.update(_certificate_sans(cert))
    docker_host = _registry_host_for_docker(host, {n for n in cert_names if n}, port)
    user = values.get("HARBOR_USERNAME") or "admin"
    password = values.get("HARBOR_PASSWORD") or ""
    if not password:
        raise CliError(
            tr("尚未配置 HARBOR_PASSWORD", "HARBOR_PASSWORD is not configured")
        )
    project = (
        values.get("REGISTRY_PROJECT")
        or values.get("HARBOR_PROJECT")
        or "e2b-orchestration"
    )
    return HarborEndpoint(
        api=f"https://{docker_host}/api/v2.0",
        host=docker_host,
        user=user,
        password=password,
        project=project,
        ca_file=ca_file,
    )


def _auth_headers(endpoint: HarborEndpoint) -> dict[str, str]:
    return basic_auth_header(endpoint.user, endpoint.password)


def _request(
    endpoint: HarborEndpoint,
    method: str,
    path: str,
    *,
    timeout: float = 30,
) -> tuple[int, str]:
    """Perform one authenticated Harbor API request via urllib.

    The password travels in the Authorization header only; it never appears in
    a process argument list.  TLS verification always stays enabled and uses
    the Harbor CA file when one is available.
    """

    return http.request(
        method,
        f"{endpoint.api}{path}",
        headers=_auth_headers(endpoint),
        timeout=timeout,
        ca_file=endpoint.ca_file or None,
    )


def _get_json(endpoint: HarborEndpoint, path: str, *, timeout: float = 30):
    """GET a Harbor API path, raising CliError for non-200/invalid JSON."""

    return http.get_json(
        f"{endpoint.api}{path}",
        headers=_auth_headers(endpoint),
        timeout=timeout,
        ca_file=endpoint.ca_file or None,
    )


def list_repositories_with_counts(
    endpoint: HarborEndpoint | None = None,
) -> list[tuple[str, int]]:
    """Return every (repository, artifact count) pair, following Harbor pages."""

    ep = endpoint or load_harbor_endpoint()
    result: list[tuple[str, int]] = []
    page = 1
    page_size = 100
    while True:
        items = _get_json(
            ep,
            f"/projects/{quote(ep.project, safe='')}/repositories"
            f"?page={page}&page_size={page_size}",
            timeout=15,
        )
        if not isinstance(items, list):
            break
        for item in items:
            if not isinstance(item, dict):
                continue
            name = str(item.get("name") or "")
            name = name[len(ep.project) + 1 :] if name.startswith(ep.project + "/") else name
            if name:
                result.append((name, int(item.get("artifact_count") or 0)))
        if len(items) < page_size:
            break
        page += 1
    return result


def _fetch_artifacts(repository: str, endpoint: HarborEndpoint | None) -> tuple[str, list[dict]]:
    ep = endpoint or load_harbor_endpoint()
    repo = repository.strip().lstrip("/")
    if repo.startswith(f"{ep.project}/"):
        repo = repo[len(ep.project) + 1 :]
    encoded = quote(repo, safe="")
    items = _get_json(
        ep,
        f"/projects/{quote(ep.project, safe='')}/repositories/{encoded}/artifacts?page_size=50&with_tag=true",
        timeout=60,
    )
    return repo, items if isinstance(items, list) else []


def list_artifacts(repository: str, endpoint: HarborEndpoint | None = None) -> list[str]:
    repo, items = _fetch_artifacts(repository, endpoint)
    tags: list[str] = []
    for item in items:
        for tag in item.get("tags") or []:
            name = tag.get("name")
            if name:
                tags.append(f"{repo}:{name}")
        digest = item.get("digest")
        if digest and not (item.get("tags") or []):
            tags.append(f"{repo}@{digest}")
    return tags


def list_artifact_tags(
    repository: str, endpoint: HarborEndpoint | None = None
) -> list[str]:
    """Return unique tags in Harbor's order."""

    _, items = _fetch_artifacts(repository, endpoint)
    tags: list[str] = []
    for item in items:
        for tag in item.get("tags") or []:
            name = str(tag.get("name") or "").strip()
            if name and name not in tags:
                tags.append(name)
    return tags


#: Cube services that cache the system CA and must restart when it changes.
CUBE_TRUST_UNITS = (
    "cube-sandbox-cubemaster",
    "cube-sandbox-cubelet",
    "cube-sandbox-cube-templatecenter",
    "cube-sandbox-cube-api",
)


def sync_host_trust(endpoint: HarborEndpoint | None = None) -> list[str]:
    """Sync the Harbor CA to local trust stores; return changed paths and restarted units."""

    ep = endpoint or load_harbor_endpoint()
    cert = Path("/etc/harbor/certs/harbor.crt")
    if not cert.is_file():
        return []
    payload = cert.read_bytes()
    changed: list[str] = []

    anchors = Path("/etc/pki/ca-trust/source/anchors")
    if anchors.is_dir():
        for name in ("harbor.crt", "harbor-ca.crt", "harbor-server.crt"):
            target = anchors / name
            if target.is_file() and target.read_bytes() == payload:
                continue
            if not target.is_file() and name != "harbor.crt":
                continue
            atomic_write_bytes(target, payload, mode=_CERT_MODE)
            changed.append(str(target))
        if changed:
            run(["update-ca-trust", "extract"], timeout=120, check=False)

    certs_d = Path(f"/etc/containerd/certs.d/{ep.host}")
    hosts = certs_d / "hosts.toml"
    hosts_payload = (
        f'server = "https://{ep.host}"\n\n'
        f'[host."https://{ep.host}"]\n'
        f'  ca = "{certs_d / "ca.crt"}"\n'
        '  capabilities = ["pull", "resolve"]\n'
    )
    if not hosts.is_file() or hosts.read_text(encoding="utf-8") != hosts_payload:
        certs_d.mkdir(parents=True, exist_ok=True)
        atomic_write_bytes(certs_d / "ca.crt", payload, mode=_CERT_MODE)
        atomic_write(hosts, hosts_payload, mode=_CERT_MODE)
        changed.append(str(hosts))

    docker_dir = Path(f"/etc/docker/certs.d/{ep.host}")
    docker_ca = docker_dir / "ca.crt"
    if not docker_ca.is_file() or docker_ca.read_bytes() != payload:
        docker_dir.mkdir(parents=True, exist_ok=True)
        atomic_write_bytes(docker_ca, payload, mode=_CERT_MODE)
        changed.append(str(docker_ca))

    if changed:
        # Restart running services so they reload the system cert pool.
        for unit in CUBE_TRUST_UNITS:
            if run(["systemctl", "is-active", unit], timeout=15).stdout.strip() != "active":
                continue
            run(["systemctl", "restart", unit], timeout=180, check=False)
            changed.append(f"restart {unit}")
    return changed


def docker_login_host(
    host: str,
    user: str,
    password: str,
    *,
    runner: CommandRunner | None = None,
    timeout: float = 120,
) -> str:
    """Log in to a Docker registry without exposing the password in argv.

    This is the shared implementation for the duplicate flow flagged by review
    comment #367: ``products/e2b_harbor.py:docker_login`` (reached through
    ``products/e2b.py:docker_login``) delegates here instead of building its
    own ``docker login`` command line.
    """

    args = ["docker", "login", host, "--username", user, "--password-stdin"]
    stdin = password + "\n"
    if runner is not None:
        runner.run(args, timeout=timeout, input=stdin)
    else:
        result = run(args, timeout=timeout, input=stdin)
        if result.returncode != 0:
            detail = ((result.stdout or "") + (result.stderr or "")).strip()[-300:]
            raise CliError(
                tr(
                    f"docker login 失败（{host}）: {detail}",
                    f"docker login failed ({host}): {detail}",
                )
            )
    return host


def docker_login(endpoint: HarborEndpoint | None = None, runner: CommandRunner | None = None) -> str:
    ep = endpoint or load_harbor_endpoint()
    return docker_login_host(ep.host, ep.user, ep.password, runner=runner)


def push_image(
    source: str,
    target_name: str,
    *,
    tag: str = "latest",
    endpoint: HarborEndpoint | None = None,
    runner: CommandRunner | None = None,
) -> str:
    ep = endpoint or load_harbor_endpoint()
    name = target_name.strip().lstrip("/")
    if name.startswith(f"{ep.project}/"):
        name = name[len(ep.project) + 1 :]
    if ":" in name.rsplit("/", 1)[-1]:
        dest = f"{ep.host}/{ep.project}/{name}"
    else:
        dest = f"{ep.host}/{ep.project}/{name}:{tag}"
    docker_login(ep, runner=runner)
    commands = [
        ["docker", "tag", source, dest],
        ["docker", "push", dest],
    ]
    for cmd in commands:
        if runner is not None:
            runner.run(cmd, timeout=900)
        else:
            result = run(cmd, timeout=900)
            if result.returncode != 0:
                detail = ((result.stdout or "") + (result.stderr or "")).strip()[-300:]
                raise CliError(
                    tr(
                        f"{' '.join(cmd)} 失败: {detail}",
                        f"{' '.join(cmd)} failed: {detail}",
                    )
                )
    return dest


def delete_repository(repository: str, endpoint: HarborEndpoint | None = None) -> str:
    ep = endpoint or load_harbor_endpoint()
    repo = repository.strip().lstrip("/")
    if repo.startswith(f"{ep.project}/"):
        repo = repo[len(ep.project) + 1 :]
    encoded = quote(repo, safe="")
    code, body = _request(
        ep,
        "DELETE",
        f"/projects/{quote(ep.project, safe='')}/repositories/{encoded}",
        timeout=60,
    )
    if code not in (200, 202, 204):
        raise CliError(
            tr(
                f"删除 Harbor 仓库失败（HTTP {code}）: {body[:200]}",
                f"Failed to delete the repository (HTTP {code}): {body[:200]}",
            )
        )
    return repo


def probe_http(url: str, timeout: float = 3, *, ca_file: str | Path | None = None) -> bool:
    """Return True whenever *url* answers with any HTTP status."""

    try:
        status, _body = http.request("GET", url, timeout=timeout, ca_file=ca_file or None)
    except CliError:
        return False
    return status > 0
