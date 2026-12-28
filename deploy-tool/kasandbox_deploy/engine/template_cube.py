"""Cube template operations for the manage panel."""

from __future__ import annotations

import json
import os
import re
import uuid
from dataclasses import dataclass

from ..core import http
from ..core.bundle import default_bundle
from ..core.bundle_compat import load_bundle_compat
from ..core.errors import CliError
from ..core.exec import output, run
from ..core.paths import CUBE_API_PORT, CUBE_PROXY_HTTP_PORT
from ..translations import tr
from . import harbor_registry
from .harbor_registry import (
    HarborEndpoint,
    list_artifacts,
    load_harbor_endpoint,
    probe_http,
)
from .template_naming import alias_from_image

#: CubeMaster's default HTTP API (the cubemastercli global flags do not set
#: another address/port).  Template creation is submitted directly so the
#: registry password stays in the JSON body instead of the CLI argv.
#: Request and response shapes mirror CubeMaster's
#: ``cmd/cubemastercli/commands/cubebox/template.go``
#: (``TemplateCreateFromImageCommand``) and its ``CreateTemplateFromImageReq``
#: type; ``cubemastercli tpl watch`` is still used for build progress.
CUBEMASTER_API = "http://127.0.0.1:8089"


@dataclass(frozen=True)
class CubeTemplateRow:
    template_id: str
    alias: str
    status: str
    job_id: str
    image: str


def cube_available() -> bool:
    return probe_http(f"http://127.0.0.1:{CUBE_API_PORT}/health")


def list_template_rows_fast() -> list["CubeTemplateRow"] | None:
    """Fetch templates via the cube-api.

    HTTP errors (401/500) and transport failures raise :class:`CliError`
    instead of looking like an empty template list.  The return type keeps
    ``None`` for callers that still implement a CLI fallback; this
    implementation never returns ``None``.
    """

    data = http.get_json(
        f"http://127.0.0.1:{CUBE_API_PORT}/templates",
        timeout=5,
    )
    if not isinstance(data, (list, dict)):
        raise CliError("cube-api template response is not a JSON array/object")
    if isinstance(data, dict):
        data = data.get("templates") or data.get("data") or []
    rows: list[CubeTemplateRow] = []
    for item in data if isinstance(data, list) else []:
        if not isinstance(item, dict):
            continue
        template_id = str(item.get("templateID") or item.get("templateId") or "")
        if not template_id:
            continue
        aliases = item.get("aliases") or []
        rows.append(
            CubeTemplateRow(
                template_id=template_id,
                alias=str(aliases[0]) if aliases else "",
                status=str(item.get("status") or ""),
                job_id=str(item.get("buildID") or ""),
                image=str(item.get("imageInfo") or ""),
            )
        )
    return rows


def list_templates() -> str:
    text = output(["cubemastercli", "tpl", "list"], timeout=60)
    if not text:
        result = run(["cubemastercli", "tpl", "list"], timeout=60)
        raise CliError(f"cubemastercli tpl list failed: {(result.stdout or '')[-300:]}")
    return text


def parse_template_rows(text: str) -> list[CubeTemplateRow]:
    """Parse the ``cubemastercli tpl list`` table."""

    rows: list[CubeTemplateRow] = []
    for line in text.splitlines():
        line = line.rstrip()
        if not line or line.startswith("TEMPLATE_ID") or set(line.strip()) <= {"-", " "}:
            continue
        parts = line.split()
        if len(parts) < 2 or not parts[0].startswith("tpl-"):
            continue
        template_id = parts[0]
        alias = parts[1] if parts[1] != "-" else ""
        status = parts[2] if len(parts) > 2 else ""
        # The BACKEND column is often empty; JOB_ID is a UUID.
        job_id = ""
        image = ""
        for token in parts[3:]:
            if re.fullmatch(
                r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
                token,
                flags=re.I,
            ):
                job_id = token
            elif "/" in token or token.startswith("http"):
                image = token
        rows.append(
            CubeTemplateRow(
                template_id=template_id,
                alias=alias,
                status=status,
                job_id=job_id,
                image=image,
            )
        )
    return rows


def resolve_template_id(query: str, rows: list[CubeTemplateRow] | None = None) -> str:
    """Resolve a template ID, alias, or job ID to ``tpl-…``."""

    query = query.strip()
    if not query:
        raise CliError("Template identifier must not be empty")
    if rows is None:
        rows = parse_template_rows(list_templates())
    if query.startswith("tpl-"):
        for row in rows:
            if row.template_id == query:
                return query
        # Allow deleting an ID not yet in the list (it may have just been created).
        return query
    matches = [row for row in rows if row.alias == query]
    if len(matches) == 1:
        return matches[0].template_id
    if len(matches) > 1:
        ids = ", ".join(m.template_id for m in matches)
        raise CliError(f"Alias {query!r} matches multiple templates: {ids}; use TEMPLATE_ID")
    job_matches = [row for row in rows if row.job_id == query]
    if len(job_matches) == 1:
        return job_matches[0].template_id
    if len(job_matches) > 1:
        ids = ", ".join(m.template_id for m in job_matches)
        raise CliError(f"Job ID {query!r} matches multiple templates: {ids}")
    hint = "Use the TEMPLATE_ID (tpl-…) or ALIAS from the first column; do not use the JOB_ID UUID unless it is unique"
    raise CliError(f"Template not found: {query!r}. {hint}")


def default_guest_image(tag: str | None = None) -> str:
    """Return Cube's default guest image with the ``:49999/health`` probe."""

    if tag is None:
        compat = load_bundle_compat(default_bundle("cube"))
        tag = os.environ.get("KASANDBOX_CUBE_GUEST_TAG") or compat.cube_guest_tag
    try:
        ep = load_harbor_endpoint()
        try:
            tags = list_artifacts("openeuler", ep)
        except CliError:
            tags = []
        preferred = [item for item in tags if item.endswith(f":{tag}")]
        # Skip probe-less :24.03-custom, a shell image for E2B make.
        chosen = (preferred or [f"openeuler:{tag}"])[0]
        return f"{ep.host}/{ep.project}/{chosen}"
    except CliError:
        return f"openeuler:{tag}"


def _rewrite_harbor_host_to_cert(image: str) -> str:
    """Rewrite an image host to the Harbor host covered by the certificate."""

    try:
        ep = load_harbor_endpoint()
    except CliError:
        return image
    if "/" not in image:
        return image
    hostport, rest = image.split("/", 1)
    hostname = hostport.rsplit(":", 1)[0] if ":" in hostport else hostport
    cert_host = ep.host.split(":")[0]
    if hostname == cert_host:
        return image
    # Only rewrite references that point at the local Harbor port.
    port = hostport.rsplit(":", 1)[-1] if ":" in hostport else ""
    ep_port = ep.host.rsplit(":", 1)[-1] if ":" in ep.host else ""
    if port and ep_port and port != ep_port:
        return image
    return f"{ep.host}/{rest}"


def validate_image_ref(image: str) -> str:
    image = image.strip().strip('"').strip("'")
    if not image:
        raise CliError("Image reference must not be empty")
    if image in {"1", "2", "3", "0"} or len(image) < 3:
        raise CliError(
            f"Invalid image reference: {image!r}. Example: {default_guest_image()}"
        )
    if "://" in image:
        raise CliError(
            "Do not add an http:// or https:// prefix; use host:port/project/name:tag"
        )
    # Require a path separator or an explicit registry/name:tag.
    if "/" not in image and image.count(":") != 1:
        raise CliError(
            f"Image reference is incomplete: {image!r}. Expected "
            "host:30443/project/name:tag or registry/name:tag"
        )
    hostport = image.split("/", 1)[0]
    hostname = hostport.rsplit(":", 1)[0] if ":" in hostport else hostport
    # Catch typos like AAA172.168.178.71:30443/...
    if re.match(r"^[A-Za-z]+\d{1,3}(?:\.\d{1,3}){3}$", hostname):
        raise CliError(
            f"Invalid image host: {hostname!r} (no letters before the IP)."
            f"Correct example: {default_guest_image()}"
        )
    if re.search(r"[^A-Za-z0-9._:-]", hostname):
        raise CliError(f"Image host contains invalid characters: {hostname!r}")
    rewritten = _rewrite_harbor_host_to_cert(image)
    return rewritten


def _failure_detail(text: str, limit: int = 800) -> str:
    """Extract the failure line from cubemastercli output."""

    lines = [line.strip() for line in (text or "").splitlines() if line.strip()]
    for line in reversed(lines):
        low = line.lower()
        if "failed" in low or "fail:" in low or "error" in low or "失败" in line:
            return line[-limit:]
    return " ".join((text or "").split())[-limit:]


def find_ready_alias(alias: str) -> "CubeTemplateRow | None":
    """Return the template if an alias with the same name is already READY."""

    alias = (alias or "").strip()
    if not alias:
        return None
    try:
        rows = list_template_rows_fast()
    except CliError:
        rows = None
    if rows is None:
        # The fast cube-api failed; fall back to the CLI, and let its error
        # surface when that fails too.
        rows = parse_template_rows(list_templates())
    for row in rows:
        if row.alias == alias and row.status.upper() == "READY":
            return row
    return None


def _create_from_image_payload(
    image: str,
    alias: str,
    writable_layer: str,
    endpoint: HarborEndpoint | None,
) -> dict:
    """Build the same request cubemastercli's create-from-image sends.

    Credentials are JSON body fields only; keeping them out of argv prevents
    other local users from reading the Harbor password via ps/proc.
    """

    probe_path = "/health"
    probe_timeout_ms = 30000
    probe_period_ms = 100
    payload: dict = {
        "requestID": str(uuid.uuid4()),
        "source_image_ref": image,
        "alias": alias,
        "writable_layer_size": writable_layer,
        "exposed_ports": [49999, 49983],
        "instance_type": "cubebox",
        "network_type": "tap",
        "with_cube_ca": True,
        "with_cube_ca_env": True,
        "container_overrides": {
            "probe": {
                "probe_handler": {
                    "http_get": {"path": probe_path, "port": 49999, "host": ""}
                },
                "timeout_ms": probe_timeout_ms,
                "period_ms": probe_period_ms,
                "failure_threshold": (probe_timeout_ms + probe_period_ms - 1)
                // probe_period_ms,
                "success_threshold": 1,
                "probe_timeout_ms": 300,
            }
        },
    }
    if endpoint is not None:
        payload["registry_username"] = endpoint.user
        payload["registry_password"] = endpoint.password
    return payload


def _submit_create_from_image(payload: dict) -> dict:
    """POST the create-from-image request to CubeMaster and validate the reply."""

    data = http.request_json(
        "POST",
        f"{CUBEMASTER_API}/cube/template/from-image",
        json_body=payload,
        timeout=120,
    )
    if not isinstance(data, dict):
        raise CliError(
            f"CubeMaster returned an unexpected response: {json.dumps(data, ensure_ascii=False)[:300]}"
        )
    ret = data.get("ret")
    if isinstance(ret, dict):
        ret_code = ret.get("ret_code")
        if ret_code not in (None, 200):
            message = ret.get("ret_msg") or ret.get("ret_reason") or ""
            raise CliError(
                tr(
                    f"CubeMaster 创建模板失败（ret_code {ret_code}）: {message} · "
                    f"{json.dumps(data, ensure_ascii=False)[:300]}",
                    f"CubeMaster failed to create the template (ret_code {ret_code}): {message} · "
                    f"{json.dumps(data, ensure_ascii=False)[:300]}",
                )
            )
    return data


def _probe_failure_hint(detail: str) -> str:
    if "49999" in detail and "connection refused" in detail:
        return (
            "\nReason: no process is listening on :49999/health inside the guest. "
            f"Use the {default_guest_image()} image (includes envd and probe), "
            "not openeuler:24.03 / :24.03-custom, which only provide a shell."
        )
    return ""


def create_from_image(
    image: str,
    alias: str = "",
    *,
    endpoint: HarborEndpoint | None = None,
    writable_layer: str = "1G",
) -> str:
    image = validate_image_ref(image)
    # Derive the alias from the image name when none is given.
    alias = (alias or "").strip() or alias_from_image(image, max_len=64)
    if alias in {"1", "2", "3", "0"} or not re.fullmatch(
        r"[a-z0-9][a-z0-9-]{0,63}", alias
    ):
        raise CliError(
            f"Invalid alias: {alias!r}. Must match ^[a-z0-9][a-z0-9-]{{0,63}}$, "
            "e.g. openeuler-24-03"
        )
    existing = find_ready_alias(alias)
    if existing is not None:
        return (
            f"Already ready: {alias} (id={existing.template_id}); "
            "delete it to rebuild"
        )
    ep = endpoint
    # Self-signed Harbor images require registry credentials.
    if ":30443/" in image or "harbor" in image.lower() or re.match(r"^\d+\.\d+\.\d+\.\d+:", image):
        ep = ep or load_harbor_endpoint()
        # Refresh Harbor trust first; stale certs make cubemastercli fail with x509 errors.
        try:
            harbor_registry.sync_host_trust(ep)
        except (CliError, OSError):
            pass
    # Submit via CubeMaster's JSON API: the password lives in the request body
    # and never in a process argument list.  Watching is delegated to the CLI,
    # which needs no credentials for `tpl watch --job-id`.
    response = _submit_create_from_image(
        _create_from_image_payload(image, alias, writable_layer, ep)
    )
    job = response.get("job")
    job_id = str(job.get("job_id") or "") if isinstance(job, dict) else ""
    template_id = str(job.get("template_id") or "") if isinstance(job, dict) else ""
    if not job_id:
        raise CliError(
            "CubeMaster response has no job_id: "
            + json.dumps(response, ensure_ascii=False)[:300]
        )
    result = run(
        ["cubemastercli", "tpl", "watch", "--job-id", job_id], timeout=1800
    )
    if result.returncode != 0:
        detail = _failure_detail(
            (result.stdout or "") + (result.stderr or "")
        )
        raise CliError(f"Template build failed: {detail}{_probe_failure_hint(detail)}")
    submitted = f"job_id: {job_id}" + (
        f"\ntemplate_id: {template_id}" if template_id else ""
    )
    body = "\n".join(
        part for part in (submitted, (result.stdout or "").strip()) if part
    ).strip()
    hint = f"\nHint: set CUBE_PROXY_PORT_HTTP={CUBE_PROXY_HTTP_PORT} when running the SDK on the same host"
    return (body or f"Submitted create-from-image alias={alias}") + hint


def delete_template(template_id: str) -> str:
    resolved = resolve_template_id(template_id)
    result = run(
        ["cubemastercli", "tpl", "delete", "--template-id", resolved],
        timeout=300,
    )
    if result.returncode != 0:
        raise CliError(f"Template deletion failed: {(result.stdout or '')[-400:]}")
    note = "" if resolved == template_id.strip() else f" (resolved {template_id.strip()} to {resolved})"
    return (result.stdout or "").strip() or f"Deleted {resolved}{note}"
