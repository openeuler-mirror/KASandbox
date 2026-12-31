"""Optional bundle compatibility manifest (``metadata/compat.json``).

Older bundles without it fall back to the defaults in this module.
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass, fields, replace
from pathlib import Path
from typing import Any

from .errors import CliError
from ..translations import tr

COMPAT_RELATIVE_PATH = Path("metadata") / "compat.json"

DEFAULT_WEBHOOK_IMAGE = "localhost/kasandbox/e2b-webhook:agentenv-0.2.4"
DEFAULT_CRI_PREFIX = "0.2.4-cri."
DEFAULT_AGENTENV_TEMPLATE_IMAGE = "openeuler:24.03"
DEFAULT_AGENTENV_TEMPLATE_TAR = "images/openeuler-24.03.tar"
DEFAULT_AGENTENV_DEMO_BASE_TAR = "images/agentenv-demo-base-arm64.tar"
DEFAULT_AGENTENV_WEBHOOK_IMAGE_TAR = "images/agentenv-webhook-arm64.tar"
DEFAULT_AGENTENV_NATIVE_ASSETS = (
    "aenv-linux-aarch64.tar.gz",
    "aenv-server-linux-aarch64.tar.gz",
)
DEFAULT_E2B_KERNEL_GLOBS = ("/fc-kernels/vmlinux-*/arm64/vmlinux.bin",)
DEFAULT_E2B_REDIS_VERSION = "7.4.4-alpine"
DEFAULT_CUBE_GUEST_TAG = "24.03-cube"
DEFAULT_CUBE_DOCKER_MAJOR = 25
DEFAULT_E2B_DOCKER_VERSION = "25.0.5"
DEFAULT_COMPOSE_VERSION = "2.40.2"
DEFAULT_E2B_WEBHOOK_CHART_VERSION = "0.1.0"
DEFAULT_AGENTENV_CLUSTER_CHART_VERSION = "0.1.0"
DEFAULT_E2B_TEMPLATE_CANDIDATES = (
    "openeuler:24.03-custom",
    "openeuler:24.03-lts",
    "openeuler:24.03",
    "ubuntu:22.04-custom",
    "ubuntu:22.04",
)
DEFAULT_E2B_TEMPLATE_FALLBACK = "openeuler:24.03"
DEFAULT_AGENTENV_TEMPLATE_CANDIDATES = (
    "openeuler:24.03",
    "openeuler:24.03-custom",
    "openeuler:24.03-lts",
    "openeuler:24.03-cube",
)
DEFAULT_AGENTENV_TEMPLATE_FALLBACK = "openeuler:24.03"

_STR_FIELDS = {
    "webhook_image": DEFAULT_WEBHOOK_IMAGE,
    "agentenv_cri_prefix": DEFAULT_CRI_PREFIX,
    "agentenv_template_image": DEFAULT_AGENTENV_TEMPLATE_IMAGE,
    "agentenv_template_tar": DEFAULT_AGENTENV_TEMPLATE_TAR,
    "agentenv_demo_base_tar": DEFAULT_AGENTENV_DEMO_BASE_TAR,
    "agentenv_webhook_image_tar": DEFAULT_AGENTENV_WEBHOOK_IMAGE_TAR,
    "e2b_redis_version": DEFAULT_E2B_REDIS_VERSION,
    "cube_guest_tag": DEFAULT_CUBE_GUEST_TAG,
    "min_docker_version": DEFAULT_E2B_DOCKER_VERSION,
    "min_compose_version": DEFAULT_COMPOSE_VERSION,
    "e2b_webhook_chart_version": DEFAULT_E2B_WEBHOOK_CHART_VERSION,
    "agentenv_cluster_chart_version": DEFAULT_AGENTENV_CLUSTER_CHART_VERSION,
    "e2b_template_fallback": DEFAULT_E2B_TEMPLATE_FALLBACK,
    "agentenv_template_fallback": DEFAULT_AGENTENV_TEMPLATE_FALLBACK,
}
_TUPLE_FIELDS = {
    "agentenv_native_assets": DEFAULT_AGENTENV_NATIVE_ASSETS,
    "e2b_kernel_globs": DEFAULT_E2B_KERNEL_GLOBS,
    "e2b_template_candidates": DEFAULT_E2B_TEMPLATE_CANDIDATES,
    "agentenv_template_candidates": DEFAULT_AGENTENV_TEMPLATE_CANDIDATES,
    "kasandbox_compatible_versions": (),
}
_INT_FIELDS = {
    "cube_docker_major": DEFAULT_CUBE_DOCKER_MAJOR,
}


@dataclass(frozen=True)
class BundleCompat:
    """Parsed compatibility manifest; undeclared fields use the old-bundle defaults."""

    webhook_image: str = DEFAULT_WEBHOOK_IMAGE
    agentenv_cri_prefix: str = DEFAULT_CRI_PREFIX
    agentenv_template_image: str = DEFAULT_AGENTENV_TEMPLATE_IMAGE
    agentenv_template_tar: str = DEFAULT_AGENTENV_TEMPLATE_TAR
    agentenv_demo_base_tar: str = DEFAULT_AGENTENV_DEMO_BASE_TAR
    agentenv_webhook_image_tar: str = DEFAULT_AGENTENV_WEBHOOK_IMAGE_TAR
    agentenv_native_assets: tuple[str, ...] = DEFAULT_AGENTENV_NATIVE_ASSETS
    e2b_kernel_globs: tuple[str, ...] = DEFAULT_E2B_KERNEL_GLOBS
    e2b_redis_version: str = DEFAULT_E2B_REDIS_VERSION
    cube_guest_tag: str = DEFAULT_CUBE_GUEST_TAG
    cube_docker_major: int = DEFAULT_CUBE_DOCKER_MAJOR
    min_docker_version: str = DEFAULT_E2B_DOCKER_VERSION
    min_compose_version: str = DEFAULT_COMPOSE_VERSION
    e2b_webhook_chart_version: str = DEFAULT_E2B_WEBHOOK_CHART_VERSION
    agentenv_cluster_chart_version: str = DEFAULT_AGENTENV_CLUSTER_CHART_VERSION
    e2b_template_candidates: tuple[str, ...] = DEFAULT_E2B_TEMPLATE_CANDIDATES
    e2b_template_fallback: str = DEFAULT_E2B_TEMPLATE_FALLBACK
    agentenv_template_candidates: tuple[str, ...] = DEFAULT_AGENTENV_TEMPLATE_CANDIDATES
    agentenv_template_fallback: str = DEFAULT_AGENTENV_TEMPLATE_FALLBACK
    #: Optional: KASandbox version fragments compatible with AgentENV; empty means no extra check.
    kasandbox_compatible_versions: tuple[str, ...] = ()


def _compat_path(bundle: Path | None) -> Path | None:
    if bundle is None:
        return None
    return Path(bundle) / COMPAT_RELATIVE_PATH


def _read_compat_json(bundle: Path) -> dict[str, Any]:
    path = _compat_path(bundle)
    if path is None or not path.is_file():
        return {}
    try:
        payload = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, UnicodeError, json.JSONDecodeError) as exc:
        raise CliError(
            tr(
                f"离线包兼容清单格式错误: {path}: {exc}",
                f"Invalid bundle compatibility manifest: {path}: {exc}",
            )
        ) from exc
    if not isinstance(payload, dict):
        raise CliError(
            tr(
                f"离线包兼容清单必须是 JSON 对象: {path}",
                f"The bundle compatibility manifest must be a JSON object: {path}",
            )
        )
    return payload


def _validate_value(path: Path, key: str, value: Any, expected: str) -> Any:
    if expected == "str":
        if not isinstance(value, str) or not value.strip():
            raise CliError(
                tr(
                    f"离线包兼容清单字段 {key} 必须是非空字符串: {path}",
                    f"Bundle compatibility field {key} must be a non-empty string: {path}",
                )
            )
        return value.strip()
    if expected == "int":
        if not isinstance(value, int) or isinstance(value, bool):
            raise CliError(
                tr(
                    f"离线包兼容清单字段 {key} 必须是整数: {path}",
                    f"Bundle compatibility field {key} must be an integer: {path}",
                )
            )
        return value
    raise AssertionError(expected)


def load_bundle_compat(bundle: Path | None) -> BundleCompat:
    """Read ``<bundle>/metadata/compat.json``; return defaults when it is missing."""

    if bundle is None:
        return BundleCompat()
    payload = _read_compat_json(bundle)
    if not payload:
        return BundleCompat()
    path = _compat_path(bundle)
    assert path is not None
    known = {f.name for f in fields(BundleCompat)}
    values: dict[str, Any] = {}
    for key, value in payload.items():
        if key not in known:
            continue
        if key in _STR_FIELDS:
            values[key] = _validate_value(path, key, value, "str")
        elif key in _TUPLE_FIELDS:
            if not isinstance(value, list) or any(
                not isinstance(item, str) for item in value
            ):
                raise CliError(
                    tr(
                        f"离线包兼容清单字段 {key} 必须是字符串数组: {path}",
                        f"Bundle compatibility field {key} must be an array of strings: {path}",
                    )
                )
            # An empty array overrides the default (e.g. disable the version allowlist).
            values[key] = tuple(item.strip() for item in value)
        elif key in _INT_FIELDS:
            values[key] = _validate_value(path, key, value, "int")
    return replace(BundleCompat(), **values)


def version_tuple(text: str) -> tuple[int, ...] | None:
    """Extract a numeric version from ``25.0.5`` / ``Docker version 25.0.5`` / ``v2.40.2``."""

    match = re.search(r"(?<![0-9])v?(\d+(?:\.\d+){0,3})", str(text or ""))
    if match is None:
        return None
    return tuple(int(part) for part in match.group(1).split("."))


def version_at_least(actual: str, minimum: str) -> bool:
    """Semantic version comparison; returns False when either side fails to parse."""

    left, right = version_tuple(actual), version_tuple(minimum)
    if left is None or right is None:
        return False
    size = max(len(left), len(right))
    return left + (0,) * (size - len(left)) >= right + (0,) * (size - len(right))


def _chart_webhook_image(bundle: Path | None) -> str:
    """Read the webhook image reference from the AgentENV Helm chart's values.yaml."""

    if bundle is None:
        return ""
    roots = [Path(bundle)] if Path(bundle).name == "agentenv" else [
        Path(bundle).parent / "agentenv"
    ]
    for root in roots:
        values = root / "helm" / "values.yaml"
        if not values.is_file():
            continue
        try:
            text = values.read_text(encoding="utf-8")
        except (OSError, UnicodeError):
            continue
        for line in text.splitlines():
            match = re.match(
                r"""^\s*["']?image["']?\s*:\s*["']?([^"'\s#]+)""",
                line,
            )
            if match:
                image = match.group(1).strip()
                if "e2b-webhook" in image:
                    return image
    return ""


def resolve_webhook_image(bundle: Path | None = None) -> str:
    """Resolve the webhook image tag the current bundle should add.

    Priority: AgentENV chart values, current bundle compat, sibling AgentENV compat, default.
    """

    chart = _chart_webhook_image(bundle)
    if chart:
        return chart
    compat = load_bundle_compat(bundle)
    if compat.webhook_image != DEFAULT_WEBHOOK_IMAGE:
        return compat.webhook_image
    if bundle is not None:
        sibling = Path(bundle).parent / "agentenv"
        if sibling != Path(bundle) and (sibling / COMPAT_RELATIVE_PATH).is_file():
            sibling_compat = load_bundle_compat(sibling)
            if sibling_compat.webhook_image != DEFAULT_WEBHOOK_IMAGE:
                return sibling_compat.webhook_image
    return compat.webhook_image


def bundle_compat_for(owner: object) -> BundleCompat:
    """Compat for test stubs: read it only from a real Path, never from Mock attributes."""

    cache = getattr(owner, "__dict__", None)
    if isinstance(cache, dict):
        cached = cache.get("compat")
        if isinstance(cached, BundleCompat):
            return cached
    bundle = getattr(owner, "bundle", None)
    if isinstance(bundle, (str, Path)):
        return load_bundle_compat(Path(bundle))
    return BundleCompat()


def cri_version_compatible(version: str, prefix: str) -> bool:
    return str(version or "").startswith(prefix)


def kasandbox_version_allowed(installed: str, allowed: tuple[str, ...]) -> bool:
    """Whether the installed KASandbox matches an AgentENV version fragment.

    An empty allowlist or missing KASandbox always passes.
    """

    if installed in ("", "missing") or not allowed:
        return True
    return any(fragment in installed for fragment in allowed)
