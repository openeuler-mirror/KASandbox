"""E2B template operations for the manage panel."""

from __future__ import annotations

import datetime as dt
import json
import os
import re
import shutil
import time
import uuid
from pathlib import Path

from ..core import http
from ..core.bundle import default_bundle
from ..core.bundle_compat import load_bundle_compat
from ..core.env import read_env_file
from ..core.errors import CliError, CommandTimeout
from ..core.exec import run
from ..core.paths import log_dir
from ..core.paths import E2B_API_PORT, E2B_DIR, E2B_ENV
from .harbor_registry import list_artifacts, load_harbor_endpoint, probe_http
from .template_naming import alias_from_image


def alias_prefix_from_image(image: str) -> str:
    """Derive a template alias prefix from an image reference."""

    return alias_from_image(image, max_len=30)


def find_ready_alias(alias: str) -> dict | None:
    """Return the template record if ``alias`` is ready, otherwise ``None``."""

    alias = alias.strip()
    if not alias:
        return None
    # API/auth failures must not masquerade as "no such alias": let them reach
    # the user instead of silently rebuilding over a template we could not see.
    records = list_template_records()
    for rec in records:
        names = [part.strip() for part in str(rec.get("alias") or "").split(",")]
        if alias in names and str(rec.get("status") or "").lower() == "ready":
            return rec
    return None


def team_api_key() -> str:
    """Return the E2B API key from .env or /root/.e2b/config.json."""

    values = read_env_file(E2B_ENV) if E2B_ENV.is_file() else {}
    key = values.get("E2B_API_KEY") or values.get("API_KEY") or ""
    if key:
        return key
    cfg = Path("/root/.e2b/config.json")
    if not cfg.is_file():
        return ""
    try:
        payload = json.loads(cfg.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return ""
    return str(
        payload.get("teamApiKey")
        or payload.get("apiKey")
        or payload.get("accessToken")
        or ""
    )


def api_base() -> tuple[str, str]:
    # Use the reserved local port 13000, not Cube's :3000 or Harbor's IP.
    return f"http://127.0.0.1:{E2B_API_PORT}", team_api_key()


def e2b_available() -> bool:
    # Health check needs no API key.
    return probe_http(f"http://127.0.0.1:{E2B_API_PORT}/health")


def list_template_records() -> list[dict]:
    """Return template metadata for the manage page."""

    base, key = api_base()
    if not key:
        raise CliError("Missing E2B Team API key; cannot list templates")
    # get_json checks the HTTP status: a 401/500 must raise, never read as an
    # empty template list.  The API key stays in the request header.
    data = http.get_json(
        f"{base}/templates",
        headers={"X-API-Key": key},
        timeout=20,
    )
    items = (
        data
        if isinstance(data, list)
        else (data.get("templates") or data.get("items") or [])
        if isinstance(data, dict)
        else []
    )
    records: list[dict] = []
    for item in items if isinstance(items, list) else []:
        if not isinstance(item, dict):
            continue
        aliases = item.get("aliases") or item.get("alias") or ""
        if isinstance(aliases, list):
            alias = ", ".join(str(a) for a in aliases)
        else:
            alias = str(aliases)
        records.append(
            {
                "template_id": str(
                    item.get("templateID") or item.get("templateId") or item.get("id") or ""
                ),
                "alias": alias,
                "status": str(item.get("buildStatus") or item.get("status") or ""),
                "build_id": str(item.get("buildID") or ""),
                "updated_at": str(item.get("updatedAt") or item.get("createdAt") or ""),
            }
        )
    return records


def list_templates() -> str:
    base, key = api_base()
    if not key:
        raise CliError(
            "Missing E2B Team API key. Check teamApiKey in /root/.e2b/config.json "
            "or set E2B_API_KEY in .env"
        )
    headers = {"X-API-Key": key}
    last_detail = ""
    for path in ("/templates", "/v1/templates", "/v2/templates"):
        try:
            code, payload = http.request(
                "GET", f"{base}{path}", headers=headers, timeout=60
            )
        except CliError as exc:
            last_detail = str(exc)
            continue
        if code in (401, 403):
            raise CliError(
                f"E2B API authentication failed (HTTP {code}, {base}{path}). teamApiKey may have expired; re-run the seed step or update config.json"
            )
        if code != 200:
            last_detail = f"HTTP {code}: {payload[:160]}"
            continue
        try:
            data = json.loads(payload) if payload.strip() else []
        except json.JSONDecodeError:
            return payload
        lines = [f"{'ALIAS':<28} {'STATUS':<10} ID", "-" * 56]
        items = (
            data
            if isinstance(data, list)
            else (data.get("templates") or data.get("items") or [])
            if isinstance(data, dict)
            else []
        )
        if not isinstance(items, list):
            return payload
        for item in items:
            if not isinstance(item, dict):
                continue
            alias = item.get("aliases") or item.get("alias") or item.get("name") or ""
            if isinstance(alias, list):
                alias = ",".join(str(a) for a in alias)
            tid = item.get("templateID") or item.get("templateId") or item.get("id") or ""
            status = str(item.get("buildStatus") or item.get("status") or "")
            lines.append(f"{(alias or '-'):<28} {status:<10} {tid}")
        if len(lines) == 2:
            lines.append("(empty)")
        return "\n".join(lines)
    raise CliError(
        f"Cannot list E2B templates (API {base}). {last_detail or 'verify that e2b-api is ready'}"
    )


def _resolve_create_template_script() -> Path | None:
    """Return a create_template script configured for port 13000."""

    preferred = E2B_DIR / "create_template_13000.py"
    if preferred.is_file():
        return preferred
    base = E2B_DIR / "create_template.py"
    if not base.is_file():
        return None
    try:
        text = base.read_text(encoding="utf-8")
    except OSError:
        return base
    if f":{E2B_API_PORT}" in text and ":3000" not in text:
        return base
    patched = text.replace(":3000", f":{E2B_API_PORT}")
    tmp = Path("/tmp/create_template_kasandbox_13000.py")
    try:
        tmp.write_text(patched, encoding="utf-8")
        return tmp
    except OSError:
        return base


def _format_create_failure(stdout: str) -> str:
    text = (stdout or "").strip()
    if not text:
        return "(no output)"
    # Prefer failure lines; otherwise keep the tail, not a truncated "Build started".
    fail_lines = [line for line in text.splitlines() if "创建失败" in line or "Error" in line or "error" in line]
    if fail_lines:
        detail = " | ".join(fail_lines[-3:])[:800]
    else:
        detail = text[-800:]
    if "Missing packages detected" in text or "Failed to download metadata for repo" in text:
        detail += f" | Hint: {_BAKE_HINT}"
    return detail


def _format_create_success(stdout: str) -> str:
    """Extract a readable success summary from create_template output."""

    lines = [line.strip() for line in (stdout or "").splitlines() if line.strip()]
    aliases: list[str] = []
    for line in lines:
        if "创建成功" in line:
            aliases.append(line)
        if line.startswith("成功:"):
            aliases.append(line)
    named = [line for line in lines if "（镜像变体" in line]
    if named:
        names = [item.split("（", 1)[0].strip() for item in named][:5]
        return "Built: " + ", ".join(names)
    if aliases:
        return " | ".join(aliases[-3:])[:240]
    return "Build completed"


def _pick_repo_tag(
    tags: list[str],
    *,
    preferred_suffixes: tuple[str, ...],
    fallback: str,
) -> str:
    for suffix in preferred_suffixes:
        hits = [tag for tag in tags if tag.endswith(suffix)]
        if hits:
            return hits[0]
    return tags[0] if tags else fallback


def default_build_image() -> str:
    """Return the default build image, preferring an ``openeuler`` image in Harbor."""

    compat = load_bundle_compat(default_bundle("e2b"))
    try:
        ep = load_harbor_endpoint()
    except CliError:
        return compat.e2b_template_fallback
    grouped: dict[str, list[str]] = {}
    for candidate in compat.e2b_template_candidates:
        repo, sep, tag = candidate.partition(":")
        if sep and repo and tag:
            grouped.setdefault(repo, []).append(tag)
    for repo, tags in grouped.items():
        try:
            artifacts = list_artifacts(repo, ep)
        except CliError:
            artifacts = []
        if not artifacts:
            continue
        suffixes = tuple(f":{tag}" for tag in tags)
        chosen = _pick_repo_tag(
            artifacts,
            preferred_suffixes=suffixes,
            fallback=f"{repo}:{tags[-1]}",
        )
        return f"{ep.registry}/{chosen}"
    return compat.e2b_template_fallback


def _log_timing(phase: str, detail: str, elapsed: float) -> None:
    """Append a build timing line to the log; print it when ``KASANDBOX_BUILD_TIMING=1``."""

    line = f"[e2b-build] {phase}  {elapsed:.1f}s  {detail}"
    try:
        log_dir().mkdir(parents=True, exist_ok=True)
        with (log_dir() / "template-build.log").open("a", encoding="utf-8") as handle:
            handle.write(f"{dt.datetime.now().isoformat(timespec='seconds')} {line}\n")
    except OSError:
        pass
    if os.environ.get("KASANDBOX_BUILD_TIMING") == "1":
        print(line)


def _split_reference(image: str) -> tuple[str, str, str]:
    """Split an image reference into (registry, repo, tag)."""

    head, _, rest = image.partition("/")
    if not rest or not ("." in head or ":" in head or head == "localhost"):
        return "", image, ""
    repo, _, tag = rest.rpartition(":")
    if not repo or "/" in repo.rsplit("/", 1)[-1] or not tag or "@" in tag:
        return head, rest, ""
    return head, repo, tag


def _preflight_image_tag(image: str) -> None:
    """Ensure the image tag exists in Harbor before building."""

    registry, repo, tag = _split_reference(image)
    if not tag:
        return
    try:
        ep = load_harbor_endpoint()
    except CliError:
        return
    if registry and registry != ep.host:
        return                                    # Skip external registries.
    name = repo[len(ep.project) + 1 :] if repo.startswith(f"{ep.project}/") else repo
    try:
        tags = list_artifacts(name, ep)
    except CliError as exc:
        # Only a missing repository is turned into the helpful hint below;
        # auth/5xx responses must stay visible instead of looking like 404.
        if "HTTP 404" not in str(exc):
            raise
        available = _pull_404_hint()
        raise CliError(
            f"Harbor 里没有仓库 {ep.project}/{name}（{ep.host}）；"
            f"{available or '先推送一个基础镜像再构建'}"
        ) from None
    wanted = f"{name}:{tag}"
    if any(item == wanted or item.startswith(f"{name}@") for item in tags):
        return
    suggestions = ", ".join(tags) if tags else "(该仓库下没有 tag)"
    raise CliError(
        f"Harbor 的 {ep.project}/{name} 没有 tag {tag}；可用：{suggestions}"
    )


def _pull_404_hint() -> str:
    try:
        ep = load_harbor_endpoint()
    except CliError:
        return ""
    found: list[str] = []
    for repo in ("openeuler", "ubuntu"):
        try:
            found.extend(list_artifacts(repo, ep))
        except CliError:
            continue
    if not found:
        return "No base image found in Harbor; push openeuler:24.03 or run build.sh --make first"
    return "Available base images in Harbor: " + ", ".join(found)


#: Packages E2B provisioning needs; preflight checks them to avoid slow in-VM dnf.
_PROVISION_PACKAGES = (
    "systemd shadow-utils passwd openssh-server sudo chrony socat curl "
    "ca-certificates fuse3 iptables git nfs-utils less nftables iputils jq "
    "bash tar iproute findutils"
).split()

_BAKE_HINT = (
    "the base image lacks E2B runtime packages; bake them in on the host "
    "(docker run + dnf install + commit) and push to Harbor, so provisioning "
    "does not need in-VM package downloads"
)


def _remove_container(name: str) -> None:
    """Best-effort removal of a preflight container after a client timeout."""

    try:
        run(["docker", "rm", "-f", name], timeout=30, check=False)
    except (CliError, OSError):
        pass


def _preflight_missing_packages(image: str) -> list[str] | None:
    """Return provision packages missing from an RPM-based image; ``None`` skips the check."""

    if shutil.which("docker") is None:
        return None
    head = image.split("/", 1)[0]
    if "/" not in image or not ("." in head or ":" in head or head == "localhost"):
        return None
    probe = (
        "if command -v rpm >/dev/null 2>&1; then "
        f"rpm -q {' '.join(_PROVISION_PACKAGES)}; else echo NON_RPM_IMAGE; fi"
    )
    # A named container can be force-removed if the docker client times out;
    # killing the client alone can leave ``docker run --rm`` containers behind.
    container = f"kasandbox-e2b-preflight-{os.getpid()}-{uuid.uuid4().hex[:8]}"
    try:
        result = run(
            [
                "docker",
                "run",
                "--rm",
                "--name",
                container,
                "--entrypoint",
                "/bin/sh",
                image,
                "-c",
                probe,
            ],
            timeout=300,
        )
    except CommandTimeout:
        _remove_container(container)
        return None
    except (CliError, OSError, TimeoutError):
        return None
    if result.returncode != 0:
        return None
    out = result.stdout or ""
    if "NON_RPM_IMAGE" in out:
        return None
    return re.findall(r"package (\S+) is not installed", out)


def _cleanup_timed_out_templates(aliases: list[str]) -> None:
    """Best-effort cleanup after a build timed out with an unknown job state."""

    for alias in aliases:
        try:
            delete_template(alias)
        except (CliError, OSError):
            pass



def create_template(image: str, *, template_count: int = 1, force: bool = False) -> str:
    """Build an E2B template from an OCI image; skip if ready unless ``force``."""

    image = image.strip()
    if not image:
        raise CliError("image must not be empty")
    # Normalize short names to Harbor refs; otherwise template-manager pulls from Docker Hub.
    if "/" not in image.rsplit(":", 1)[0]:
        try:
            endpoint = load_harbor_endpoint()
        except CliError:
            endpoint = None
        if endpoint is not None:
            image = f"{endpoint.registry}/{image}"
    count = int(template_count)
    # Check the tag exists in Harbor before pulling.
    _preflight_image_tag(image)

    prefix = alias_prefix_from_image(image)
    if count == 1 and not force:
        existing = find_ready_alias(f"{prefix}-1")
        if existing is not None:
            tid = existing.get("template_id") or "?"
            return (
                f"Already ready: {prefix}-1 (id={tid}); no rebuild is needed. Delete it to rebuild."
            )

    # Fail fast when the image lacks packages; in-VM dnf is slow and fails.
    missing = _preflight_missing_packages(image)
    if missing:
        raise CliError(
            f"Base image is missing E2B runtime packages: {', '.join(missing)}. "
            f"Build would hang on slow in-VM dnf and fail; {_BAKE_HINT}."
        )

    script = _resolve_create_template_script()
    values = read_env_file(E2B_ENV) if E2B_ENV.is_file() else {}
    # API uses local 13000; the Harbor host must be a certificate SAN.
    try:
        harbor = load_harbor_endpoint()
        harbor_ip = harbor.host.split(":")[0]
    except CliError:
        harbor_ip = (values.get("SERVER_IP") or "127.0.0.1").strip()
    started = time.monotonic()
    _log_timing("开始构建", image, 0.0)
    build_aliases = [f"{prefix}-{index}" for index in range(1, count + 1)]
    if script is not None and script.is_file():
        try:
            result = run(
                [
                    "python3",
                    str(script),
                    "--server-ip",
                    "127.0.0.1",
                    "--harbor-ip",
                    harbor_ip,
                    "--image",
                    image,
                    "--template-count",
                    str(count),
                ],
                cwd=E2B_DIR,
                timeout=3600,
            )
        except CommandTimeout:
            # The server-side build may still be running; remove whatever was
            # created so a timed-out build does not leak templates.
            _cleanup_timed_out_templates(build_aliases)
            raise
        if result.returncode != 0:
            detail = _format_create_failure(result.stdout or "")
            if "404" in detail and "failed to pull image" in detail:
                detail += "; " + _pull_404_hint()
            raise CliError(f"Template build failed: {detail}")
        body = (result.stdout or "").strip()
        # The script can exit 0 after an internal failure; scan output for failure lines.
        if "创建失败" in body and "创建成功" not in body:
            raise CliError(f"Template build failed: {_format_create_failure(body)}")
        summary = _format_create_success(body)
        elapsed = int(time.monotonic() - started)
        return f"{summary} (elapsed {elapsed}s)"

    # Without the official script, use the SDK directly.
    try:
        ep = load_harbor_endpoint()
        full = image if "/" in image else f"{ep.registry}/{image}"
    except CliError:
        full = image
    alias = f"{prefix}-1" if count == 1 else prefix
    key = team_api_key()
    if not key:
        raise CliError(
            "Missing E2B Team API key; cannot build a template without create_template.py"
        )
    # The key is passed via the child environment only (never argv / source).
    py = (
        "import os\n"
        f"os.environ['E2B_API_URL']='http://127.0.0.1:{E2B_API_PORT}'\n"
        "os.environ['E2B_HTTP_SSL']='false'\n"
        "key = os.environ.get('E2B_API_KEY', '')\n"
        "if not key:\n"
        "    raise SystemExit('E2B_API_KEY is not set')\n"
        "from e2b import Template, default_build_logger\n"
        f"Template.build(Template().from_image({full!r}), alias={alias!r}, "
        "cpu_count=2, memory_mb=2048, on_build_logs=default_build_logger(), skip_cache=True)\n"
        "print('OK')\n"
    )
    try:
        result = run(
            ["python3", "-c", py],
            timeout=3600,
            env={**os.environ, "E2B_API_KEY": key},
        )
    except CommandTimeout:
        _cleanup_timed_out_templates([alias])
        raise
    if result.returncode != 0:
        raise CliError(
            "E2B build failed: no create_template script on this node and e2b.Template.build is unavailable. "
            f" Detail: {_format_create_failure(result.stdout or '')}"
        )
    elapsed = int(time.monotonic() - started)
    body = (result.stdout or "").strip() or "Template.build completed"
    return f"{body} (elapsed {elapsed}s)"


def delete_template(template_id: str) -> str:
    template_id = template_id.strip()
    if not template_id:
        raise CliError("template id/alias must not be empty")
    base, key = api_base()
    headers = {"X-API-Key": key} if key else {}
    for path in (
        f"/templates/{template_id}",
        f"/v1/templates/{template_id}",
        f"/v2/templates/{template_id}",
    ):
        code, payload = http.request(
            "DELETE", f"{base}{path}", headers=headers, timeout=120
        )
        if code in (200, 204, 202):
            return f"Deleted {template_id} (HTTP {code})"
        if code == 404:
            continue
        raise CliError(f"Deletion failed (HTTP {code}): {payload[:300]}")
    raise CliError(
        f"The current E2B API ({base}) does not provide a template deletion endpoint; delete {template_id} via the console or an upstream tool"
    )
