"""AgentENV template operations for the manage panel."""

from __future__ import annotations

import json
import re
import shutil
import time
from pathlib import Path

from ..core import http
from ..core.bundle import default_bundle
from ..core.bundle_compat import load_bundle_compat
from ..core.errors import CliError
from ..core.exec import output, run
from ..core.fs import atomic_write
from ..core.paths import AGENTENV_HTTP_PORT
from ..translations import tr
from .harbor_registry import list_artifacts, load_harbor_endpoint
from .template_naming import alias_from_image

AENV_CONFIG = Path("/var/lib/aenv/config/config.toml")


def agentenv_available() -> bool:
    if shutil.which("aenv") is None:
        return False
    try:
        status, _payload = http.request(
            "GET", f"http://127.0.0.1:{AGENTENV_HTTP_PORT}/", timeout=3
        )
    except CliError:
        return False
    return status > 0


def _is_registry_ref(image: str) -> bool:
    """Return whether ``image`` includes an explicit registry host."""

    if "/" not in image:
        return False
    registry = image.split("/", 1)[0]
    return "." in registry or ":" in registry or registry == "localhost"


def resolve_pull_image(image: str) -> str:
    """Resolve short image names to a local Harbor reference."""

    image = image.strip()
    if not image or _is_registry_ref(image):
        return image
    leaf = image.split("/")[-1]
    repo = leaf.split(":", 1)[0] or "openeuler"
    tag = leaf.split(":", 1)[1] if ":" in leaf else ""
    try:
        ep = load_harbor_endpoint()
    except CliError:
        return image
    try:
        tags = list_artifacts(repo, ep)
    except CliError as exc:
        # Only a missing repository/resolution may fall back to the original
        # reference; auth/5xx errors from Harbor must surface to the user.
        if "HTTP 404" in str(exc):
            if tag:
                raise CliError(
                    tr(
                        f"Harbor 的 {ep.registry}/{repo} 没有 tag {tag}（仓库不存在）",
                        f"Harbor repository {ep.registry}/{repo} has no tag {tag} (repository not found)",
                    )
                ) from exc
            return image
        raise
    if tag:
        # An explicit tag must match exactly.  Silently substituting another
        # version hides the user's typo and builds the wrong template.
        wanted = f"{repo}:{tag}"
        if wanted in tags:
            return f"{ep.registry}/{wanted}"
        available = ", ".join(tags) if tags else tr("（该仓库下没有 tag）", "(no tags in this repository)")
        raise CliError(
            tr(
                f"Harbor 的 {ep.registry}/{repo} 没有 tag {tag}；可用标签: {available}",
                f"Harbor repository {ep.registry}/{repo} has no tag {tag}; available tags: {available}",
            )
        )
    if not tags:
        return image
    compat = load_bundle_compat(default_bundle("agentenv"))
    compat_tags: list[str] = []
    for candidate in compat.agentenv_template_candidates:
        c_repo, sep, c_tag = candidate.partition(":")
        if sep and c_repo == repo and c_tag:
            compat_tags.append(c_tag)
    preferred = [f"{repo}:{c_tag}" for c_tag in compat_tags]
    for candidate in preferred:
        if candidate in tags:
            return f"{ep.registry}/{candidate}"
    suffixes = [f":{c_tag}" for c_tag in compat_tags]
    for suffix in suffixes:
        hits = [item for item in tags if item.endswith(suffix)]
        if hits:
            return f"{ep.registry}/{hits[0]}"
    return f"{ep.registry}/{tags[0]}"


def default_pull_image() -> str:
    """Return the default AgentENV pull image, preferring Harbor."""

    try:
        resolved = resolve_pull_image("openeuler:24.03")
    except CliError:
        resolved = "openeuler:24.03"
    if _is_registry_ref(resolved):
        return resolved
    listed = output(["docker", "images", "--format", "{{.Repository}}:{{.Tag}}"], timeout=15)
    images = {line.strip() for line in listed.splitlines() if line.strip()}
    for item in (
        "openeuler/openeuler:24.03-lts",
        "openeuler-24.03-lts-sp3:latest",
    ):
        if item in images:
            # Prefer the Harbor reference; aenv pulls through regctl, not local Docker images.
            try:
                harbor = resolve_pull_image("openeuler:24.03")
            except CliError:
                harbor = item
            return harbor if _is_registry_ref(harbor) else item
    return load_bundle_compat(default_bundle("agentenv")).agentenv_template_fallback




def _registry_host_of(image: str) -> str:
    if not _is_registry_ref(image):
        return ""
    return image.split("/", 1)[0].strip()


def ensure_registry_allowed(image: str) -> str:
    """Ensure the image registry is allowed in aenv; patch and restart if needed."""

    host = _registry_host_of(image)
    if not host or not AENV_CONFIG.is_file():
        return ""
    try:
        text = AENV_CONFIG.read_text(encoding="utf-8")
    except OSError as exc:
        raise CliError(f"Cannot read {AENV_CONFIG}: {exc}") from exc
    match = re.search(
        r"^allowed_registries\s*=\s*\[(.*?)\]\s*$", text, flags=re.MULTILINE
    )
    if not match:
        return ""
    raw = match.group(1)
    existing = [
        item.strip().strip("'\"")
        for item in raw.split(",")
        if item.strip().strip("'\"")
    ]
    if host in existing:
        return ""
    existing.append(host)
    rendered = ", ".join(f'"{item}"' for item in existing)
    new_text = (
        text[: match.start()]
        + f"allowed_registries = [{rendered}]"
        + text[match.end() :]
    )
    try:
        atomic_write(AENV_CONFIG, new_text)
    except OSError as exc:
        raise CliError(
            f"Cannot write {AENV_CONFIG} (root required). Add {host} to "
            f"[image.resolver].allowed_registries, then run systemctl restart aenv"
        ) from exc
    restart = run(["systemctl", "restart", "aenv"], timeout=120)
    if restart.returncode != 0:
        raise CliError(
            f"allowed_registries += {host} written, but restarting aenv failed: "
            f"{(restart.stdout or '')[-300:]}"
        )
    # Wait for the API to recover before the next pull.
    for _ in range(30):
        if agentenv_available():
            break
        time.sleep(0.5)
    return f"Allowed registry {host} and restarted aenv"


#: Only an explicit "no templates" response means an empty list.  Auth errors
#: and other failures must stay visible instead of looking like no templates.
_EMPTY_STATE_MARKERS = ("no templates",)
#: Template statuses that mean a build is still in progress and must not be
#: deleted behind the user's back.  (aenv has shipped several spellings.)
_IN_PROGRESS_STATUSES = frozenset(
    {
        "building",
        "pending",
        "creating",
        "pulling",
        "distributing",
        "queued",
        "initializing",
        "preparing",
        "importing",
        "starting",
        "in_progress",
        "in-progress",
        "rebuilding",
        "processing",
        "waiting",
    }
)


def _is_empty_state(result) -> bool:
    """Return whether a failed CLI call means "no templates yet"."""

    text = ((result.stdout or "") + (result.stderr or "")).lower()
    return any(marker in text for marker in _EMPTY_STATE_MARKERS)


def list_template_records() -> list[dict]:
    try:
        result = run(
            ["aenv", "template", "list", "--output", "json"],
            timeout=60,
            merge_stderr=False,
        )
    except OSError as exc:
        raise CliError(f"aenv 不可用: {exc}") from exc
    if result.returncode != 0:
        if _is_empty_state(result):
            return []
        detail = ((result.stdout or "") + (result.stderr or "")).strip()
        raise CliError(f"aenv template list failed: {detail[-300:] or '无输出'}")
    raw = (result.stdout or "").strip()
    if not raw or raw in ("(empty)", "(no templates)", "[]") or "no templates" in raw.lower():
        return []
    try:
        data = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise CliError(f"aenv template list is not valid JSON: {raw[:300]}") from exc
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
        names = item.get("names") or item.get("aliases") or item.get("name") or ""
        if isinstance(names, list):
            name = ", ".join(str(part) for part in names)
        else:
            name = str(names)
        records.append(
            {
                "template_id": str(
                    item.get("templateID") or item.get("templateId") or item.get("id") or ""
                ),
                "alias": name,
                "status": str(item.get("buildStatus") or item.get("status") or ""),
                "build_id": str(item.get("buildID") or item.get("buildId") or ""),
            }
        )
    return records


def find_template(name: str) -> dict | None:
    """Find a template by name, regardless of status."""

    name = name.strip()
    if not name:
        return None
    # Do not swallow auth/API failures: only a successful list proves absence.
    records = list_template_records()
    for rec in records:
        aliases = [part.strip() for part in str(rec.get("alias") or "").split(",")]
        if name in aliases:
            return rec
    return None




def list_templates() -> str:
    """Return raw template list text, or an empty string when none exist."""

    try:
        result = run(
            ["aenv", "template", "list", "--output", "json"],
            timeout=60,
            merge_stderr=False,
        )
    except OSError as exc:
        raise CliError(f"aenv 不可用: {exc}") from exc
    if result.returncode != 0:
        if _is_empty_state(result):
            return ""
        detail = ((result.stdout or "") + (result.stderr or "")).strip()
        raise CliError(f"aenv template list failed: {detail[-300:] or '无输出'}")
    text = (result.stdout or "").strip()
    if not text or text in ("(empty)", "(no templates)", "[]") or "no templates" in text.lower():
        return ""
    return text


def name_from_image(image: str) -> str:
    """Derive a template name from an image reference."""

    return alias_from_image(image, max_len=63)


def pull_template(image: str, name: str = "", *, force: bool = False) -> str:
    """Build a template from an OCI reference; skip if ready unless ``force``."""

    image = image.strip()
    if not image:
        raise CliError("OCI image reference must not be empty")
    resolved = resolve_pull_image(image)
    name = (name or "").strip() or name_from_image(resolved)
    existing = find_template(name)
    if existing is not None:
        status = str(existing.get("status") or "").lower()
        tid = existing.get("template_id") or ""
        if status == "ready" and not force:
            return (
                f"Already ready: {name} (id={tid or '?'}); delete it to rebuild"
            )
        if status in _IN_PROGRESS_STATUSES:
            raise CliError(
                tr(
                    f"模板 {name} 正在构建中（状态: {status}），已跳过删除；"
                    "请等待构建结束，或手动删除后再重试",
                    f"Template {name} is still {status}; refusing to delete a template "
                    "while its build is in progress. Wait for it to finish or delete it "
                    "manually, then retry.",
                )
            )
        # Delete a conflicting same-named template before rebuilding.
        delete_template(tid or name)
    allow_note = ensure_registry_allowed(resolved)
    started = time.monotonic()
    result = run(["aenv", "pull", resolved, "--name", name], timeout=3600)
    if result.returncode != 0:
        detail = (result.stdout or "")[-500:]
        if "docker.io" in detail or "i/o timeout" in detail or "dial tcp" in detail:
            detail += (
                "; short names resolve via Docker Hub. Use a Harbor reference instead, e.g. "
                f"{resolve_pull_image('openeuler:24.03')}"
            )
        if "allowed registry" in detail:
            detail += (
                f"; add {_registry_host_of(resolved) or 'Harbor'} to "
                f"allowed_registries in {AENV_CONFIG} and restart aenv"
            )
        raise CliError(f"aenv pull failed: {detail}")
    elapsed = int(time.monotonic() - started)
    body = (result.stdout or "").strip() or f"Pulled {resolved} -> {name}"
    notes: list[str] = [f"elapsed {elapsed}s"]
    if resolved != image:
        notes.append(f"rewrote short name {image} → {resolved}")
    if allow_note:
        notes.append(allow_note)
    return f"{body} ({'; '.join(notes)})"


def delete_template(name_or_id: str) -> str:
    name_or_id = name_or_id.strip()
    if not name_or_id:
        raise CliError("Template name/ID must not be empty")
    # Subcommand varies by version: delete / rm / remove.
    help_text = output(["aenv", "template", "--help"], timeout=10).lower()
    if "delete" in help_text:
        args = ["aenv", "template", "delete", name_or_id]
    elif " rm" in f" {help_text}" or help_text.startswith("rm") or "\nrm" in help_text:
        args = ["aenv", "template", "rm", name_or_id]
    elif "remove" in help_text:
        args = ["aenv", "template", "remove", name_or_id]
    else:
        # Fall back to the top-level delete.
        top = output(["aenv", "--help"], timeout=10).lower()
        if "template" in top:
            raise CliError(
                "The current aenv does not expose template delete/rm; upgrade AgentENV or remove the template manually "
                f"{name_or_id}"
            )
        raise CliError("aenv CLI not found")
    result = run(args, timeout=300)
    if result.returncode != 0:
        raise CliError(f"Deletion failed: {(result.stdout or '')[-400:]}")
    return (result.stdout or "").strip() or f"Deleted {name_or_id}"
