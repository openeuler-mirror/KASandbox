"""Shared cri-multiplex consumer detection.

Both UninstallFlow (before releasing shared CRI resources) and AgentENV's
restore path (before removing its own CRI integration) must use the same
definition of "who still depends on cri-multiplex".
"""

from __future__ import annotations

import json
import shutil
from pathlib import Path
from typing import Callable, Sequence

from .env import output as default_output
from .env import rpm_query as default_rpm_query
from .exec import run

#: (package, label, units) pairs for components that may use the shared CRI.
CRI_CONSUMERS: tuple[tuple[str, str, tuple[str, ...]], ...] = (
    ("agentenv", "AgentENV", ("aenv",)),
    ("cubesandbox", "Cube", ("cube-sandbox-cubelet", "cube-sandbox-cubemaster")),
)


def kubelet_pid() -> int:
    pids = default_output(["pgrep", "-x", "kubelet"]).split()
    return int(pids[0]) if pids and pids[0].isdigit() else 0


def kubelet_cri_endpoint() -> str:
    try:
        args = Path(f"/proc/{kubelet_pid()}/cmdline").read_bytes().split(b"\0")
    except (OSError, ValueError):
        return ""
    # kubelet's argv uses --container-runtime-endpoint=... (double dash).
    for arg in args:
        text = arg.lstrip(b"-").decode(errors="replace")
        if text.startswith("container-runtime-endpoint="):
            return text[len("container-runtime-endpoint="):]
    return ""


def has_live_sandboxes() -> bool:
    """Return whether AgentENV or Cube still has live sandboxes."""

    if shutil.which("aenv") is not None:
        result = run(["aenv", "list", "--output", "json"], timeout=30)
        if result.returncode == 0:
            text = (result.stdout or "").strip()
            if text.startswith("[") and text not in ("[]", ""):
                try:
                    if json.loads(text):
                        return True
                except ValueError:
                    pass
    if shutil.which("cubeopscli") is not None:
        result = run(["cubeopscli", "sandbox", "list"], timeout=30)
        if result.returncode == 0 and (result.stdout or "").strip():
            lines = [
                line
                for line in (result.stdout or "").splitlines()[1:]
                if line.strip()
            ]
            if lines:
                return True
    return False


def cri_consumers(
    *,
    exclude_packages: frozenset[str] | set[str] = frozenset(),
    consumers: Sequence[tuple[str, str, tuple[str, ...]]] = CRI_CONSUMERS,
    rpm_query: Callable[[str], str] = default_rpm_query,
    output: Callable[..., str] = default_output,
    kubelet_endpoint: Callable[[], str] = kubelet_cri_endpoint,
    has_live_sandboxes: Callable[[], bool] = has_live_sandboxes,
) -> list[str]:
    """Return components that still depend on the shared cri-multiplex.

    Callers may pass their own command helpers so existing test seams keep
    working while the actual detection logic lives here.
    """

    reasons: list[str] = []
    for package, label, units in consumers:
        if package in exclude_packages:
            continue
        if rpm_query(package) != "missing":
            reasons.append(f"{label} 已安装")
            continue
        if any(
            output(["systemctl", "is-active", unit]).strip() == "active"
            for unit in units
        ):
            reasons.append(f"{label} 运行中")

    endpoint = kubelet_endpoint()
    if "cri-multiplex.sock" in endpoint:
        reasons.append("kubelet 已接入该 CRI")

    if has_live_sandboxes():
        reasons.append("仍有沙箱在运行")
    return reasons
