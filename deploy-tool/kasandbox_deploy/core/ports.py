"""Canonical port allocation for every product on a shared host.

The table is the single source of truth; ``core.paths`` derives its constants from it.
"""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class PortPreset:
    """One listening port that a product owns.

    ``bind`` is ``"all"``, ``"loopback"`` or an address; presets clash on matching proto/port/bind.
    """

    component: str
    name: str
    port: int
    proto: str = "tcp"
    bind: str = "all"
    env: tuple[tuple[str, str], ...] = ()
    flexible: bool = False
    note: str = ""

    def key(self) -> tuple[str, int, str, str]:
        return (self.bind, self.port, self.proto, self.component)


PORT_PRESETS: tuple[PortPreset, ...] = (
    # -- ingress ---------------------------------------------------------
    PortPreset("ingress", "http", 80, note="*.e2b.app 入口"),
    PortPreset("ingress", "https", 443),
    # -- harbor ----------------------------------------------------------
    PortPreset(
        "harbor", "http", 2900, env=(("HARBOR_HTTP_PORT", "2900"),),
        note="Harbor 实际只用 HTTPS，HTTP 仅重定向",
    ),
    PortPreset(
        "harbor", "https", 30443, env=(("HARBOR_HTTPS_PORT", "30443"),),
        note="镜像推拉（templates/orchestrator 使用）",
    ),
    # -- E2B Runtime -----------------------------------------------------
    PortPreset("e2b", "api", 13000, env=(("API_PORT", "13000"),)),
    PortPreset("e2b", "api_grpc", 5009, env=(("API_GRPC_PORT", "5009"),)),
    PortPreset("e2b", "edge_api", 3001, env=(("EDGE_API_PORT", "3001"),)),
    PortPreset("e2b", "edge_proxy", 3002, env=(("EDGE_PROXY_PORT", "3002"),)),
    PortPreset("e2b", "edge_health", 3003, env=(("EDGE_HEALTH_PORT", "3003"),)),
    PortPreset(
        "e2b", "orchestrator", 5008,
        env=(("ORCHESTRATOR_PORT", "5008"), ("TEMPLATE_MANAGER_PORT", "5008")),
    ),
    PortPreset("e2b", "orchestrator_proxy", 5007, env=(("ORCHESTRATOR_PROXY_PORT", "5007"),)),
    PortPreset("e2b", "postgres", 5432, env=(("POSTGRES_PORT", "5432"),)),
    PortPreset("e2b", "redis", 6380, env=(("REDIS_PORT", "6380"),)),
    PortPreset("e2b", "minio", 19000, env=(("MINIO_PORT", "19000"),)),
    PortPreset("e2b", "minio_console", 19001, env=(("MINIO_CONSOLE_PORT", "19001"),)),
    PortPreset("e2b", "dns", 5353, proto="udp", env=(("DNS_PORT", "5353"),)),
    PortPreset(
        "e2b", "docker_proxy", 5000, env=(("DOCKER_REVERSE_PROXY_PORT", "5000"),)
    ),
    # -- Cube ------------------------------------------------------------
    PortPreset("cube", "api", 3000, note="cube-api（host 网络）"),
    PortPreset("cube", "mysql", 3306, bind="loopback", env=(("CUBE_SANDBOX_MYSQL_PORT", "3306"),)),
    PortPreset("cube", "redis", 6379, bind="loopback", env=(("CUBE_SANDBOX_REDIS_PORT", "6379"),)),
    PortPreset(
        "cube", "minio", 9000, bind="node",
        env=(("CUBE_SANDBOX_MINIO_API_PORT", "9000"),),
        note="one-click 脚本固定绑节点 IP",
    ),
    PortPreset(
        "cube", "minio_console", 9001, bind="loopback",
        env=(("CUBE_SANDBOX_MINIO_CONSOLE_PORT", "9001"),),
    ),
    PortPreset(
        "cube", "proxy_http", 18080, env=(("CUBE_PROXY_HTTP_PORT", "18080"),),
        note="让出 80 给 ingress-nginx",
    ),
    PortPreset(
        "cube", "proxy_https", 18443, env=(("CUBE_PROXY_HTTPS_PORT", "18443"),),
    ),
    PortPreset("cube", "proxy_grpc", 9090, env=(("CUBE_PROXY_GRPC_PORT", "9090"),)),
    PortPreset(
        "cube", "proxy_admin", 8082, bind="node",
        env=(("CUBE_PROXY_ADMIN_PORT", "8082"),),
    ),
    PortPreset("cube", "egress_admin", 9091, env=(("CUBE_EGRESS_ADMIN_PORT", "9091"),)),
    PortPreset("cube", "webui", 12088, env=(("WEB_UI_HOST_PORT", "12088"),)),
    PortPreset(
        "cube", "coredns", 53, proto="udp", bind="127.0.0.54",
        note="Cube 内部域名（.cube.app）",
    ),
    PortPreset(
        "cube", "dnsmasq", 53, proto="udp", bind="127.0.0.1",
        note="NetworkManager 托管，同时监听 169.254.254.53；.e2b.app 也由它解析",
    ),
    # -- AgentENV --------------------------------------------------------
    PortPreset("agentenv", "http", 8000),
)

#: Ports this tool does not manage but that must be avoided when co-located (Kubernetes).
EXTERNAL_PORTS: tuple[PortPreset, ...] = (
    PortPreset("k8s", "apiserver", 6443, note="kube-apiserver"),
    PortPreset("k8s", "kubelet", 10250, note="kubelet"),
    PortPreset("k8s", "etcd_client", 2379, note="etcd（单节点）"),
    PortPreset("k8s", "etcd_peer", 2380, note="etcd peer"),
)


def presets_for(component: str) -> tuple[PortPreset, ...]:
    """Return every preset owned by ``component``."""

    return tuple(preset for preset in PORT_PRESETS if preset.component == component)


def port_of(component: str, name: str) -> int:
    """Look up one port; raises ``KeyError`` when the pair is unknown."""

    for preset in PORT_PRESETS:
        if preset.component == component and preset.name == name:
            return preset.port
    raise KeyError(f"未定义的端口: {component}.{name}")


def env_updates(component: str) -> dict[str, str]:
    """Flatten the component's presets into ``ENV_KEY -> port`` pairs."""

    updates: dict[str, str] = {}
    for preset in presets_for(component):
        for key, value in preset.env:
            updates[key] = value
    return updates


def conflicts() -> list[tuple[PortPreset, PortPreset]]:
    """Return preset pairs that would fight for the same socket."""

    clashes: list[tuple[PortPreset, PortPreset]] = []
    presets = list(PORT_PRESETS)
    for index, first in enumerate(presets):
        for second in presets[index + 1:]:
            if first.proto != second.proto or first.port != second.port:
                continue
            if first.bind == second.bind:
                clashes.append((first, second))
    return clashes




def format_table() -> str:
    """Render the preset as a fixed-width table (also used by the README)."""

    header = f"{'组件':<9} {'名称':<16} {'端口':>6}  {'协议':<4} {'绑定':<14} 说明"
    lines = [header, "-" * len(header)]
    for preset in PORT_PRESETS:
        lines.append(
            f"{preset.component:<9} {preset.name:<16} {preset.port:>6}  "
            f"{preset.proto:<4} {preset.bind:<14} {preset.note}"
        )
    return "\n".join(lines)
