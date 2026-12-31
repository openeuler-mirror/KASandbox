"""Small, testable services shared by the AgentENV install flow."""

from __future__ import annotations

import ipaddress
import re
import tomllib
from pathlib import Path
from typing import Any, Callable
from urllib.parse import urlsplit

from ..core.errors import CliError


NODE_LABEL = "sandbox.cri/agentenv"
RUNTIME = "agentenv"
WEBHOOK = "e2b-webhook"
SECRET = "agentenv-api-key"
NAMESPACE = "e2b"
POD_WEBHOOK = "pod.e2b-webhook.e2b.dev"
RUNTIME_MATCH = (
    "has(object.spec.runtimeClassName) && object.spec.runtimeClassName == 'agentenv'"
)
POD_CREATE = {
    "apiGroups": [""],
    "apiVersions": ["v1"],
    "resources": ["pods"],
    "operations": ["CREATE"],
}
# Covers kubelet's 60s GC plus the mux 120s grace and 60s scan cycle.
PROBE_CLEANUP_TIMEOUT = 210
PROBE_CLEANUP_POLL = 5


def api_is_loopback(url: str) -> bool:
    hostname = urlsplit(url).hostname
    try:
        return ipaddress.ip_address(hostname).is_loopback
    except ValueError:
        return hostname == "localhost"


class ChangeLedger:
    """Persistent change ledger used to decide what rollback may undo."""

    def __init__(
        self,
        changes: dict[str, Any],
        save: Callable[[], None] | None = None,
        *,
        on_remember: Callable[[str, Any], None] | None = None,
        on_forget: Callable[[str], None] | None = None,
    ):
        self.data = changes
        self._save = save or (lambda: None)
        self._on_remember = on_remember
        self._on_forget = on_forget

    def remember(self, name: str, value: Any) -> None:
        self.data[name] = value
        if self._on_remember is not None:
            self._on_remember(name, value)
        self._save()

    def forget(self, name: str) -> None:
        self.data.pop(name, None)
        if self._on_forget is not None:
            self._on_forget(name)
        self._save()

    def owned(self, name: str) -> bool:
        """Whether this install recorded a change for ``name``."""

        return name in self.data

    def save(self) -> None:
        self._save()


class NetworkPlan:
    """Pure network-pool planning plus the validated config.toml write."""

    #: Candidate /16 pairs: 10.21/10.22, 10.31/10.32, ...
    NETWORK_POOL_BASES = tuple(range(21, 250, 10))
    #: Fallback pairs after 10.x is exhausted: 172.20/172.21, ..., 172.30/172.31.
    NETWORK_POOL_FALLBACK = tuple(range(20, 31))
    #: Fixed VM link; internal networks must not overlap it.
    VM_TAP_LINK = ipaddress.IPv4Network("169.254.0.20/30")

    def __init__(self, host: Any):
        self.host = host

    def candidate_pairs(self) -> list[tuple[str, str]]:
        """Return candidate internal network pairs; both pools stay in the same range."""

        pairs = [
            (f"10.{base}.0.0/16", f"10.{base + 1}.0.0/16")
            for base in self.NETWORK_POOL_BASES
        ]
        pairs.extend(
            (f"172.{base}.0.0/16", f"172.{base + 1}.0.0/16")
            for base in self.NETWORK_POOL_FALLBACK
        )
        return pairs

    def plan_network_pool(
        self,
        occupied: list[tuple[str, str]],
        cluster_networks: list[tuple[str, str]],
    ) -> dict[str, str]:
        """Pick a non-overlapping internal network pair; empty dict if none is found."""

        taken = []
        for value, _owner in [*occupied, *cluster_networks]:
            if "/" not in value:
                continue
            try:
                taken.append(ipaddress.ip_network(value, strict=False))
            except ValueError:
                continue
        for host_cidr, veth_cidr in self.candidate_pairs():
            host = ipaddress.IPv4Network(host_cidr)
            veth = ipaddress.IPv4Network(veth_cidr)
            if host.overlaps(veth) or host.overlaps(self.VM_TAP_LINK) or veth.overlaps(
                self.VM_TAP_LINK
            ):
                continue
            if any(host.overlaps(item) or veth.overlaps(item) for item in taken):
                continue
            return {
                "host_interaction_cidr": host_cidr,
                "veth_cidr": veth_cidr,
            }
        return {}

    def apply(self, plan: dict[str, str] | None) -> str:
        """Write the preflight network plan into config.toml before the first service start."""

        host = self.host
        if not plan:
            return ""
        path = host.config_path()
        if not path.is_file():
            return ""
        original = path.read_text(encoding="utf-8")
        try:
            parsed = tomllib.loads(original)
        except tomllib.TOMLDecodeError as exc:
            raise CliError(f"AgentENV 配置不是有效 TOML: {path}: {exc}") from exc
        internal = (parsed.get("network") or {}).get("internal") or {}
        text = original
        changes: list[str] = []
        for name in ("host_interaction_cidr", "veth_cidr"):
            want = plan.get(name)
            if not want:
                continue
            current = internal.get(name)
            if current == want:
                continue
            pattern = re.compile(rf'(?m)^(\s*{name}\s*=\s*)"[^"]*"')
            match = pattern.search(text)
            if match is not None:
                text = pattern.sub(lambda m: m.group(1) + f'"{want}"', text, count=1)
            else:
                # Key omitted => runtime uses its default. Add it inside [network.internal].
                header = re.search(r"(?m)^\s*\[network\.internal\]\s*$", text)
                if header is None:
                    raise CliError(
                        f"AgentENV 配置缺少 [network.internal]，无法写入 {name}: {path}"
                    )
                rest = text[header.end():]
                following = re.search(r"(?m)^\s*\[", rest)
                insert_at = header.end() + (following.start() if following else len(rest))
                insertion = f'{name} = "{want}"\n'
                if insert_at and text[insert_at - 1] != "\n":
                    insertion = "\n" + insertion
                text = text[:insert_at] + insertion + text[insert_at:]
            changes.append(f"{name} {current!s} → {want}")
        if not changes:
            return ""
        backup = path.with_name(path.name + ".bak-kasandbox")
        if not backup.exists():
            backup.write_text(original, encoding="utf-8")
        path.write_text(text, encoding="utf-8")
        try:
            reloaded = tomllib.loads(path.read_text(encoding="utf-8"))
            internal = (reloaded.get("network") or {}).get("internal") or {}
        except (tomllib.TOMLDecodeError, OSError) as exc:
            path.write_text(original, encoding="utf-8")
            raise CliError(
                f"AgentENV 网段写入后无法解析，已恢复原配置: {path}: {exc}"
            ) from exc
        for name in ("host_interaction_cidr", "veth_cidr"):
            want = plan.get(name)
            if want and internal.get(name) != want:
                path.write_text(original, encoding="utf-8")
                raise CliError(
                    f"AgentENV 网段写入失败：{path} 的 {name} 仍为 {internal.get(name)}，已恢复原配置"
                )
        if host.active("aenv"):
            # Config is read only at startup; restart for the new networks to take effect.
            host.command(["systemctl", "restart", "aenv"])
            host.health()
        return f"{path}：" + "；".join(changes)


def redacted_tail(result, secrets: tuple[str, ...] = ()) -> str:
    """Last line of a failed command's stderr/stdout with sensitive strings redacted."""

    text = (result.stderr or "").strip() or (result.stdout or "").strip()
    for secret in secrets:
        if secret:
            text = text.replace(secret, "[已隐藏]")
    lines = text.splitlines()
    return lines[-1][:300] if lines else "无输出"
