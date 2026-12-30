"""Shared cri-multiplex consumer detection.

Both UninstallFlow (before releasing shared CRI resources) and AgentENV's
restore path (before removing its own CRI integration) must use the same
definition of "who still depends on cri-multiplex".
"""

from __future__ import annotations

import json
import re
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

#: Default kubelet configuration when ``--config`` is not on its command line.
DEFAULT_KUBELET_CONFIG = Path("/var/lib/kubelet/config.yaml")
_KUBELET_ENDPOINT_LINE = re.compile(r"^containerRuntimeEndpoint\s*:\s*(.*?)\s*$")


def kubelet_pid() -> int:
    pids = default_output(["pgrep", "-x", "kubelet"]).split()
    return int(pids[0]) if pids and pids[0].isdigit() else 0


def _kubelet_args(pid: int | None = None) -> list[str]:
    pid = kubelet_pid() if pid is None else pid
    try:
        raw = Path(f"/proc/{pid}/cmdline").read_bytes()
    except (OSError, ValueError):
        return []
    return [part.decode(errors="replace") for part in raw.split(b"\0") if part]


def _flag_value(args: Sequence[str], name: str) -> str:
    """Return a kubelet flag value, supporting ``-flag=value`` and ``-flag value``."""

    for index, arg in enumerate(args):
        text = arg.lstrip("-")
        if text.startswith(name + "="):
            return text[len(name) + 1:]
        if arg in (f"--{name}", f"-{name}") and index + 1 < len(args):
            return args[index + 1]
    return ""


def _config_endpoint(path: Path) -> str:
    try:
        lines = path.read_text(encoding="utf-8", errors="replace").splitlines()
    except OSError:
        return ""
    for line in lines:
        match = _KUBELET_ENDPOINT_LINE.match(line)
        if not match:
            continue
        value = re.split(r"\s+#", match.group(1), maxsplit=1)[0].strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
            value = value[1:-1]
        return value.strip()
    return ""


def kubelet_config_path(pid: int | None = None) -> Path:
    """Return the config file used by kubelet, honoring ``--config``."""

    configured = _flag_value(_kubelet_args(pid), "config")
    return Path(configured).expanduser() if configured else DEFAULT_KUBELET_CONFIG


def kubelet_cri_endpoint(pid: int | None = None, *, config_path: Path | None = None) -> str:
    """Read kubelet's CRI endpoint from argv, falling back to its config file."""

    args = _kubelet_args(pid)
    # kubelet's argv uses --container-runtime-endpoint=... (double dash).
    endpoint = _flag_value(args, "container-runtime-endpoint")
    if endpoint:
        return endpoint
    if config_path is None:
        configured = _flag_value(args, "config")
        config_path = Path(configured).expanduser() if configured else DEFAULT_KUBELET_CONFIG
    return _config_endpoint(config_path)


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
