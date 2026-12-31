"""HTTP helpers that keep credentials out of process argument lists."""

from __future__ import annotations

import base64
import json
import ssl
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Mapping

from ..translations import tr
from .errors import CliError


def basic_auth_header(user: str, password: str) -> dict[str, str]:
    """Return an HTTP Basic authorization header value."""

    token = base64.b64encode(f"{user}:{password}".encode()).decode("ascii")
    return {"Authorization": f"Basic {token}"}


def bearer_header(token: str) -> dict[str, str]:
    return {"Authorization": f"Bearer {token}"}


def _ssl_context(ca_file: str | Path | None, insecure: bool) -> ssl.SSLContext | None:
    if ca_file:
        return ssl.create_default_context(cafile=str(ca_file))
    if insecure:
        return ssl._create_unverified_context()
    return None


def request(
    method: str,
    url: str,
    *,
    headers: Mapping[str, str] | None = None,
    data: str | bytes | None = None,
    json_body: Any = None,
    timeout: float = 15,
    ca_file: str | Path | None = None,
    insecure: bool = False,
    use_proxy: bool = False,
) -> tuple[int, str]:
    """Perform one HTTP request and return ``(status, text)``.

    HTTP error statuses are returned to the caller (Harbor uses 409 to mean
    "already exists").  Transport errors/timeouts raise :class:`CliError`.
    """

    if json_body is not None:
        data = json.dumps(json_body, ensure_ascii=False).encode()
        headers = {**(headers or {}), "Content-Type": "application/json"}
    payload = data.encode() if isinstance(data, str) else data
    http_request = urllib.request.Request(
        url,
        data=payload,
        headers=dict(headers or {}),
        method=method.upper(),
    )
    context = _ssl_context(ca_file, insecure)
    # The deployment tool talks to local services (Harbor, orchestrator,
    # kubectl port-forwards).  A user's http_proxy must not be used for those
    # requests, just as curl needs --noproxy '*'.  Callers may opt back in for
    # a genuinely remote URL.
    handlers: list[urllib.request.BaseHandler] = []
    if not use_proxy:
        handlers.append(urllib.request.ProxyHandler({}))
    if context is not None:
        handlers.append(urllib.request.HTTPSHandler(context=context))
    opener = urllib.request.build_opener(*handlers)
    try:
        with opener.open(http_request, timeout=timeout) as response:
            return int(response.status), response.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as exc:
        try:
            body = exc.read().decode("utf-8", "replace")
        finally:
            exc.close()
        return int(exc.code), body
    except (urllib.error.URLError, OSError, ValueError) as exc:
        raise CliError(
            tr(f"HTTP 请求失败: {url} · {exc}", f"HTTP request failed: {url} · {exc}")
        ) from exc


def request_json(
    method: str,
    url: str,
    *,
    headers: Mapping[str, str] | None = None,
    data: str | bytes | None = None,
    json_body: Any = None,
    timeout: float = 15,
    ca_file: str | Path | None = None,
    insecure: bool = False,
    use_proxy: bool = False,
    expected: tuple[int, ...] = (200,),
) -> Any:
    """Request JSON, raising a user-facing error for bad status or bad JSON."""

    status, body = request(
        method,
        url,
        headers=headers,
        data=data,
        json_body=json_body,
        timeout=timeout,
        ca_file=ca_file,
        insecure=insecure,
        use_proxy=use_proxy,
    )
    if status not in expected:
        raise CliError(
            tr(
                f"HTTP {status}: {method.upper()} {url}\n{body[:300]}",
                f"HTTP {status}: {method.upper()} {url}\n{body[:300]}",
            )
        )
    text = body.strip()
    if not text:
        return {}
    try:
        return json.loads(text)
    except json.JSONDecodeError as exc:
        raise CliError(
            tr(
                f"HTTP 响应不是有效 JSON: {method.upper()} {url}\n{body[:300]}",
                f"HTTP response is not valid JSON: {method.upper()} {url}\n{body[:300]}",
            )
        ) from exc


def get_json(
    url: str,
    *,
    headers: Mapping[str, str] | None = None,
    timeout: float = 15,
    ca_file: str | Path | None = None,
    insecure: bool = False,
    use_proxy: bool = False,
) -> Any:
    """Shared status-checking GET helper used by Harbor/benchmark/monitor code."""

    return request_json(
        "GET",
        url,
        headers=headers,
        timeout=timeout,
        ca_file=ca_file,
        insecure=insecure,
        use_proxy=use_proxy,
    )
