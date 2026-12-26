"""Shared Harbor helpers for template and Harbor management."""

from __future__ import annotations

import json
import time
from pathlib import Path
import re
from dataclasses import dataclass
from urllib.parse import quote

from ..core.env import read_env_file
from ..core.errors import CliError
from ..core.exec import CommandRunner, run
from ..core.k8s import local_k8s_node
from ..core.paths import E2B_ENV, HARBOR_HTTPS_PORT

_LOOPBACK = frozenset({"127.0.0.1", "localhost", "::1", "0.0.0.0"})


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
        raise CliError("Harbor certificate has no non-loopback address; cannot log in to the HTTPS registry")
    return f"{addresses[0]}:{port}"


@dataclass(frozen=True)
class HarborEndpoint:
    api: str
    host: str
    user: str
    password: str
    project: str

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


def _load_harbor_endpoint_uncached() -> HarborEndpoint:
    if not E2B_ENV.is_file():
        raise CliError(f"Missing Harbor configuration: {E2B_ENV}")
    values = read_env_file(E2B_ENV)
    port = values.get("HARBOR_HTTPS_PORT") or str(HARBOR_HTTPS_PORT)
    host = (values.get("HARBOR_HOST") or "").strip()
    # Only resolve the node address when needed; kubectl can take seconds.
    need_node = not host or host.startswith(":") or "$" in host
    node_ip = local_k8s_node().get("address", "") if need_node else ""
    if not host or host.startswith(":") or "$" in host:
        server = (values.get("SERVER_IP") or node_ip or "").strip()
        if not server:
            raise CliError("Cannot resolve the Harbor address (HARBOR_HOST and SERVER_IP are empty)")
        host = f"{server}:{port}" if ":" not in server else server
    cert_names = {node_ip, "harbor", "localhost", "127.0.0.1"}
    cert_names.update(
        item
        for item in (values.get("HARBOR_CERT_SANS") or "").split(",")
        if item.strip()
    )
    # IPs from the certificate, if present.
    cert_dir = values.get("HARBOR_DATA_DIR") or "/home/zhoudong/harbor/data"
    try:
        from pathlib import Path

        ca = Path(cert_dir) / "secret" / "cert" / "server.crt"
        if ca.is_file():
            text = ca.read_text(encoding="utf-8", errors="ignore")
            for match in re.finditer(r"IP Address:([0-9.]+)", text):
                cert_names.add(match.group(1))
            for match in re.finditer(r"DNS:([^\s,]+)", text):
                cert_names.add(match.group(1).strip())
    except OSError:
        pass
    docker_host = _registry_host_for_docker(host, {n for n in cert_names if n}, port)
    user = values.get("HARBOR_USERNAME") or "admin"
    password = values.get("HARBOR_PASSWORD") or ""
    if not password:
        raise CliError("HARBOR_PASSWORD is not configured")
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
    )


def _curl_json(
    method: str,
    url: str,
    *,
    user: str,
    password: str,
    data: str | None = None,
    timeout: int = 60,
) -> tuple[int, str]:
    args = ["curl", "-sk", "-o", "-", "-w", "\n%{http_code}", "-u", f"{user}:{password}", "-X", method]
    if data is not None:
        args.extend(["-H", "Content-Type: application/json", "-d", data])
    args.append(url)
    result = run(args, timeout=timeout)
    body = result.stdout or ""
    if "\n" in body:
        payload, code_s = body.rsplit("\n", 1)
    else:
        payload, code_s = body, "000"
    try:
        code = int(code_s.strip() or "0")
    except ValueError:
        code = 0
    return code, payload


def ensure_project(endpoint: HarborEndpoint | None = None) -> str:
    ep = endpoint or load_harbor_endpoint()
    code, body = _curl_json(
        "GET",
        f"{ep.api}/projects/{quote(ep.project, safe='')}",
        user=ep.user,
        password=ep.password,
        timeout=30,
    )
    if code == 200 and '"name"' in body:
        return f"{ep.project} (already exists) @ {ep.host}"
    payload = json.dumps({"project_name": ep.project, "public": True})
    code, body = _curl_json(
        "POST",
        f"{ep.api}/projects",
        user=ep.user,
        password=ep.password,
        data=payload,
        timeout=60,
    )
    if code in (201, 409) or "CONFLICT" in body:
        state = "already exists" if code == 409 or "CONFLICT" in body else "created"
        return f"{ep.project} ({state}) @ {ep.host}"
    # Verify the project after the create attempt.
    code2, body2 = _curl_json(
        "GET",
        f"{ep.api}/projects/{quote(ep.project, safe='')}",
        user=ep.user,
        password=ep.password,
        timeout=30,
    )
    if code2 == 200 and '"name"' in body2:
        return f"{ep.project} (already exists) @ {ep.host}"
    raise CliError(f"Failed to create the Harbor project (HTTP {code}): {body[:200]}")


def list_repositories(endpoint: HarborEndpoint | None = None) -> list[str]:
    ep = endpoint or load_harbor_endpoint()
    code, body = _curl_json(
        "GET",
        f"{ep.api}/projects/{quote(ep.project, safe='')}/repositories?page_size=100",
        user=ep.user,
        password=ep.password,
        timeout=60,
    )
    if code != 200:
        raise CliError(f"Failed to list repositories (HTTP {code}): {body[:200]}")
    try:
        items = json.loads(body) if body.strip() else []
    except json.JSONDecodeError as exc:
        raise CliError(f"Harbor response is not valid JSON: {body[:200]}") from exc
    names: list[str] = []
    for item in items if isinstance(items, list) else []:
        name = str(item.get("name") or "")
        # Harbor often prefixes the project name.
        if name.startswith(f"{ep.project}/"):
            name = name[len(ep.project) + 1 :]
        if name:
            names.append(name)
    return names


def list_repositories_with_counts(
    endpoint: HarborEndpoint | None = None,
) -> list[tuple[str, int]]:
    """Return (repository, artifact count) pairs in one API call."""

    ep = endpoint or load_harbor_endpoint()
    code, body = _curl_json(
        "GET",
        f"{ep.api}/projects/{quote(ep.project, safe='')}/repositories?page_size=100",
        user=ep.user,
        password=ep.password,
        timeout=15,
    )
    if code != 200:
        raise CliError(f"Failed to list repositories (HTTP {code}): {body[:200]}")
    try:
        items = json.loads(body) if body.strip() else []
    except json.JSONDecodeError as exc:
        raise CliError(f"Harbor response is not valid JSON: {body[:200]}") from exc
    result: list[tuple[str, int]] = []
    for item in items if isinstance(items, list) else []:
        if not isinstance(item, dict):
            continue
        name = str(item.get("name") or "")
        name = name[len(ep.project) + 1 :] if name.startswith(ep.project + "/") else name
        if name:
            result.append((name, int(item.get("artifact_count") or 0)))
    return result


def _fetch_artifacts(repository: str, endpoint: HarborEndpoint | None) -> tuple[str, list[dict]]:
    ep = endpoint or load_harbor_endpoint()
    repo = repository.strip().lstrip("/")
    if repo.startswith(f"{ep.project}/"):
        repo = repo[len(ep.project) + 1 :]
    encoded = quote(repo, safe="")
    code, body = _curl_json(
        "GET",
        f"{ep.api}/projects/{quote(ep.project, safe='')}/repositories/{encoded}/artifacts?page_size=50&with_tag=true",
        user=ep.user,
        password=ep.password,
        timeout=60,
    )
    if code != 200:
        raise CliError(f"Failed to list artifacts (HTTP {code}): {body[:200]}")
    try:
        items = json.loads(body) if body.strip() else []
    except json.JSONDecodeError as exc:
        raise CliError(f"Harbor response is not valid JSON: {body[:200]}") from exc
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


def list_artifact_ids(
    repository: str, endpoint: HarborEndpoint | None = None
) -> list[str]:
    """Return short digests (image IDs) for the repository's artifacts."""

    _, items = _fetch_artifacts(repository, endpoint)
    ids: list[str] = []
    for item in items:
        digest = item.get("digest") or ""
        if digest:
            ids.append(digest.split(":", 1)[-1][:12])
    return ids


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
            target.write_bytes(payload)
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
        (certs_d / "ca.crt").write_bytes(payload)
        hosts.write_text(hosts_payload, encoding="utf-8")
        changed.append(str(hosts))

    docker_dir = Path(f"/etc/docker/certs.d/{ep.host}")
    docker_ca = docker_dir / "ca.crt"
    if not docker_ca.is_file() or docker_ca.read_bytes() != payload:
        docker_dir.mkdir(parents=True, exist_ok=True)
        docker_ca.write_bytes(payload)
        changed.append(str(docker_ca))

    if changed:
        # Restart running services so they reload the system cert pool.
        for unit in CUBE_TRUST_UNITS:
            if run(["systemctl", "is-active", unit], timeout=15).stdout.strip() != "active":
                continue
            run(["systemctl", "restart", unit], timeout=180, check=False)
            changed.append(f"restart {unit}")
    return changed


def docker_login(endpoint: HarborEndpoint | None = None, runner: CommandRunner | None = None) -> str:
    ep = endpoint or load_harbor_endpoint()
    cmd = [
        "bash",
        "-lc",
        f"printf '%s' {json.dumps(ep.password)} | docker login '{ep.host}' -u '{ep.user}' --password-stdin",
    ]
    if runner is not None:
        runner.run(cmd, timeout=120)
    else:
        result = run(cmd, timeout=120)
        if result.returncode != 0:
            raise CliError(f"docker login failed: {(result.stdout or '')[-300:]}")
    return ep.host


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
                raise CliError(f"{' '.join(cmd)} failed: {(result.stdout or '')[-300:]}")
    return dest


def delete_repository(repository: str, endpoint: HarborEndpoint | None = None) -> str:
    ep = endpoint or load_harbor_endpoint()
    repo = repository.strip().lstrip("/")
    if repo.startswith(f"{ep.project}/"):
        repo = repo[len(ep.project) + 1 :]
    encoded = quote(repo, safe="")
    code, body = _curl_json(
        "DELETE",
        f"{ep.api}/projects/{quote(ep.project, safe='')}/repositories/{encoded}",
        user=ep.user,
        password=ep.password,
        timeout=60,
    )
    if code not in (200, 202, 204):
        raise CliError(f"Failed to delete the repository (HTTP {code}): {body[:200]}")
    return repo


def delete_artifact_tag(
    repository: str,
    tag: str,
    endpoint: HarborEndpoint | None = None,
) -> str:
    ep = endpoint or load_harbor_endpoint()
    repo = repository.strip().lstrip("/")
    if repo.startswith(f"{ep.project}/"):
        repo = repo[len(ep.project) + 1 :]
    encoded = quote(repo, safe="")
    code, body = _curl_json(
        "DELETE",
        f"{ep.api}/projects/{quote(ep.project, safe='')}/repositories/{encoded}/artifacts/{quote(tag, safe='')}",
        user=ep.user,
        password=ep.password,
        timeout=60,
    )
    if code not in (200, 202, 204):
        raise CliError(f"Failed to delete the artifact (HTTP {code}): {body[:200]}")
    return f"{repo}:{tag}"


def probe_http(url: str, timeout: float = 3) -> bool:
    result = run(["curl", "-sk", "-o", "/dev/null", "-w", "%{http_code}", "--max-time", str(int(timeout)), url], timeout=timeout + 2)
    code = (result.stdout or "").strip()
    return code.isdigit() and code != "000"
