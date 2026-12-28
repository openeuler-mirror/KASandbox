"""E2B ``.env`` helpers: raw values and port presets.

The installer must never bake a resolved IP into ``.env``: values such as
``MINIO_ENDPOINT="$SERVER_IP:9000"`` are templates that the deployment scripts
expand at runtime.  :func:`core.env.read_env_file` expands references and is
still what the other steps use for resolved values, so this module keeps a
small raw reader for the decisions that must look at the file as written.
"""

from __future__ import annotations

import re
from pathlib import Path

from ..core.env import e2b_redis_port
from ..core.paths import (
    CUBE_MINIO_PORT,
    E2B_API_GRPC_PORT,
    E2B_API_PORT,
    E2B_DNS_PORT,
    E2B_DOCKER_PROXY_PORT,
    E2B_EDGE_API_PORT,
    E2B_EDGE_HEALTH_PORT,
    E2B_EDGE_PROXY_PORT,
    E2B_MINIO_CONSOLE_PORT,
    E2B_MINIO_PORT,
    E2B_ORCHESTRATOR_PORT,
    E2B_ORCHESTRATOR_PROXY_PORT,
    E2B_POSTGRES_PORT,
)

_ENV_LINE = re.compile(r"^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)\s*$")

#: An endpoint that still points at Cube's MinIO port (literal IP or the
#: ``$SERVER_IP`` template).  ``${SERVER_IP}`` is accepted as well.
_MINIO_ENDPOINT = re.compile(
    rf"^(?:\d{{1,3}}(?:\.\d{{1,3}}){{3}}|\$\{{?SERVER_IP\}}?):{CUBE_MINIO_PORT}$"
)


def read_env_raw(path: Path) -> dict[str, str]:
    """Read ``KEY=VALUE`` pairs without expanding ``$VAR`` references."""

    values: dict[str, str] = {}
    try:
        lines = Path(path).read_text(encoding="utf-8").splitlines()
    except OSError:
        return values
    for line in lines:
        match = _ENV_LINE.match(line)
        if not match:
            continue
        value = match.group(2).strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
            value = value[1:-1]
        else:
            value = re.split(r"\s+#", value, maxsplit=1)[0].strip()
        values[match.group(1)] = value
    return values


def _minio_endpoint_update(endpoint: str) -> str | None:
    """Return the rewritten ``MINIO_ENDPOINT`` only when it actually changes.

    The comparison is made against the raw (unexpanded) value so a template
    such as ``$SERVER_IP:9000`` stays a template instead of being replaced by
    the current node address.
    """

    value = endpoint.strip()
    if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
        value = value[1:-1]
    if not value:
        return None
    if _MINIO_ENDPOINT.fullmatch(value):
        return f'"$SERVER_IP:{E2B_MINIO_PORT}"'
    replaced = re.sub(rf":{CUBE_MINIO_PORT}(?!\d)", f":{E2B_MINIO_PORT}", value, count=1)
    if replaced == value:
        return None
    return replaced


def e2b_host_port_updates(current: dict[str, str] | None = None) -> dict[str, str]:
    """E2B host ports; Cube keeps 3000 / 6379 / 9000.

    Harbor ports are intentionally *not* part of this table: the user may set
    ``HARBOR_HTTP_PORT`` / ``HARBOR_HTTPS_PORT`` in ``.env`` (or through the
    preset table) and a fixed value here used to overwrite the custom port.
    """

    current = current or {}
    updates = {
        "API_PORT": str(E2B_API_PORT),
        "API_GRPC_PORT": str(E2B_API_GRPC_PORT),
        "REDIS_PORT": str(e2b_redis_port(current)),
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
    }
    endpoint = (current.get("MINIO_ENDPOINT") or "").strip()
    updated_endpoint = _minio_endpoint_update(endpoint)
    if updated_endpoint is not None and updated_endpoint != endpoint:
        updates["MINIO_ENDPOINT"] = updated_endpoint
    return updates
