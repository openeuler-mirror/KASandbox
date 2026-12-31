"""Helpers for the e2b-webhook image tag expected by the AgentENV chart.

The bundle imports the image under a Harbor tag while the chart expects another;
install steps add an alias, overridable via chart values or ``metadata/compat.json``.
"""

from __future__ import annotations

from pathlib import Path

from .bundle_compat import DEFAULT_WEBHOOK_IMAGE, resolve_webhook_image
from .errors import CliError
from .exec import CommandRunner, run, run_json

#: Old-bundle default; newer bundles resolve from the chart or compat manifest.
WEBHOOK_IMAGE_TAG = DEFAULT_WEBHOOK_IMAGE


def webhook_image_tag(bundle: Path | None = None) -> str:
    """Webhook image tag the current bundle should add; chart first, then default."""

    return resolve_webhook_image(bundle)


def webhook_image_refs(payload: dict) -> tuple[list[str], list[str]]:
    """Split webhook image tag and digest references out of ``crictl images -o json``.

    Untagged images have empty ``repoTags`` but keep ``repoDigests``; tagged images win.
    """

    tags: list[str] = []
    digests: list[str] = []
    for image in payload.get("images") or []:
        if not isinstance(image, dict):
            continue
        tagged = [
            str(ref) for ref in image.get("repoTags") or [] if "e2b-webhook" in str(ref)
        ]
        if tagged:
            tags.extend(tagged)
            continue
        digests.extend(
            str(ref)
            for ref in image.get("repoDigests") or []
            if "e2b-webhook" in str(ref)
        )
    return tags, digests


def node_webhook_refs() -> tuple[list[str], list[str]]:
    # Keep stderr separate: one crictl warning must not turn the JSON payload
    # into "no webhook image present".  A missing crictl is still non-fatal.
    try:
        payload = run_json(["crictl", "images", "-o", "json"], timeout=30)
    except OSError:
        return [], []
    return webhook_image_refs(payload if isinstance(payload, dict) else {})


def ensure_webhook_chart_tag(
    *,
    runner: CommandRunner | None = None,
    target: str | None = None,
) -> str:
    """Add the tag expected by the AgentENV chart to the e2b-webhook image.

    Returns a status note; a missing image is skipped, but a failed ``ctr tag`` raises.
    """

    target = target or WEBHOOK_IMAGE_TAG
    tags, digests = node_webhook_refs()
    if target in tags:
        return "已存在目标标签"
    sources = [ref for ref in tags if ref != target] + digests
    if not sources:
        return "未导入，跳过"
    source = sources[0]
    command = ["ctr", "-n", "k8s.io", "images", "tag", source, target]
    try:
        result = runner.run(command, timeout=60) if runner is not None else run(command, timeout=60)
    except OSError as exc:
        raise CliError(f"无法执行 ctr 补 Webhook 镜像标签: {exc}") from exc
    if result.returncode != 0:
        detail = (result.stdout or result.stderr or "").strip()
        raise CliError(
            f"补齐 Webhook 镜像标签失败（source={source}）: {detail[-200:]}"
        )
    return f"{source} → {target}"
