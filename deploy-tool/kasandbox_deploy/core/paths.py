"""Filesystem locations used by the installer."""

from __future__ import annotations

import os
from pathlib import Path

E2B_DIR = Path("/opt/e2b-infra")
E2B_ENV = E2B_DIR / ".env"
E2B_WEBHOOK_RELEASE = "e2b-runtime-webhook"
AGENTENV_WEBHOOK_NAME = "agentenv-runtime-webhook"
E2B_IMAGE_ARCHIVE = Path("images/e2b-images.tar")
# Co-located ports come from the preset table in core/ports.py.
from .ports import port_of as _port

CUBE_API_PORT = _port("cube", "api")
CUBE_REDIS_PORT = _port("cube", "redis")
CUBE_MINIO_PORT = _port("cube", "minio")
CUBE_MINIO_CONSOLE_PORT = _port("cube", "minio_console")
CUBE_MYSQL_PORT = _port("cube", "mysql")
CUBE_PROXY_HTTP_PORT = _port("cube", "proxy_http")
CUBE_PROXY_HTTPS_PORT = _port("cube", "proxy_https")
CUBE_PROXY_GRPC_PORT = _port("cube", "proxy_grpc")
CUBE_PROXY_ADMIN_PORT = _port("cube", "proxy_admin")
CUBE_EGRESS_ADMIN_PORT = _port("cube", "egress_admin")
CUBE_WEBUI_PORT = _port("cube", "webui")

E2B_API_PORT = _port("e2b", "api")
E2B_REDIS_PORT = _port("e2b", "redis")
E2B_MINIO_PORT = _port("e2b", "minio")
E2B_MINIO_CONSOLE_PORT = _port("e2b", "minio_console")
E2B_EDGE_API_PORT = _port("e2b", "edge_api")
E2B_EDGE_PROXY_PORT = _port("e2b", "edge_proxy")
E2B_EDGE_HEALTH_PORT = _port("e2b", "edge_health")
E2B_ORCHESTRATOR_PORT = _port("e2b", "orchestrator")
E2B_ORCHESTRATOR_PROXY_PORT = _port("e2b", "orchestrator_proxy")
E2B_API_GRPC_PORT = _port("e2b", "api_grpc")
E2B_POSTGRES_PORT = _port("e2b", "postgres")
E2B_DNS_PORT = _port("e2b", "dns")
E2B_DOCKER_PROXY_PORT = _port("e2b", "docker_proxy")
HARBOR_HTTP_PORT = _port("harbor", "http")
HARBOR_HTTPS_PORT = _port("harbor", "https")
INGRESS_HTTP_PORT = _port("ingress", "http")
AGENTENV_HTTP_PORT = _port("agentenv", "http")

#: Units and runtime sockets for cri-multiplex / aenv (created by scripts; not owned by RPMs).
CRI_MULTIPLEX_UNIT = Path("/etc/systemd/system/cri-multiplex.service")
#: Drop-in where E2B adds CNI args to the shared mux (written on install, removed on uninstall).
MUX_CNI_DROPIN = Path("/etc/systemd/system/cri-multiplex.service.d/zz-e2b-cni.conf")
CRI_MULTIPLEX_SOCKET = Path("/run/cri-multiplex.sock")
AGENTENV_UNIT = Path("/etc/systemd/system/aenv.service")
AGENTENV_RUNTIME_DIR = Path("/run/aenv")
# AgentENV bundle lives in the bundle repository, like Cube.
AGENTENV_DEFAULT_BUNDLE = "/home/kasandbox-package/agentenv"
AGENTENV_DEFAULT_CONFIG = "<bundle>/agentenv.toml"
# Fallback when ingress-nginx cannot be pulled: local nginx forwards 80 to edge:3002.
E2B_EDGE_HTTP_ENTRY_DIR = E2B_DIR / "edge-http-entry"
#: Templates and build cache must survive reboot; /tmp is tmpfs.
E2B_TEMPLATE_STORAGE = Path("/data/e2b/templates")
E2B_BUILD_CACHE_STORAGE = Path("/data/e2b/build-cache")
E2B_EDGE_HTTP_ENTRY_CONF = E2B_EDGE_HTTP_ENTRY_DIR / "nginx.conf"
E2B_EDGE_HTTP_ENTRY_PID = E2B_EDGE_HTTP_ENTRY_DIR / "nginx.pid"
#: systemd unit that uses socat to forward host 80 to ingress/edge when nginx is unavailable.
E2B_EDGE_HTTP_ENTRY_UNIT = Path("/etc/systemd/system/e2b-edge-http-entry.service")
# Host resources registered on install and released on uninstall.
E2B_HARBOR_COMPOSE = E2B_DIR / "harbor" / "docker-compose.yml"
E2B_DNSMASQ_CONF = Path("/etc/dnsmasq.conf")
E2B_DNS_LINE = "address=/.e2b.app/127.0.0.1"
E2B_DNS_MARKER = "# kasandbox-e2b-domain"
E2B_HOSTS_MARKER = "kasandbox-e2b-domain"
E2B_HOSTS_FILE = Path("/etc/hosts")
E2B_ORCHESTRATOR_UNIT = Path("/etc/systemd/system/e2b-orchestrator.service")
E2B_HOST_PORTS = (
    E2B_API_PORT,
    E2B_EDGE_API_PORT,
    E2B_EDGE_PROXY_PORT,
    E2B_EDGE_HEALTH_PORT,
    E2B_ORCHESTRATOR_PORT,
    E2B_REDIS_PORT,
)
CUBE_BUNDLE = Path("/home/kasandbox-package/cube")
CUBE_INSTALL_SH = Path("/usr/local/services/cubetoolbox/one-click/install.sh")
CUBE_TOOLBOX = Path("/usr/local/services/cubetoolbox")
CUBE_ENV_FILE = CUBE_TOOLBOX / ".one-click.env"
CUBE_DNS_SCRIPT = CUBE_TOOLBOX / "scripts" / "systemd" / "dns-host-route-up.sh"
CUBE_DOWN_SH = Path("/usr/local/services/cubetoolbox/one-click/down.sh")
CUBE_DOWN_WITH_DEPS_SH = Path(
    "/usr/local/services/cubetoolbox/scripts/one-click/down-with-deps.sh"
)
CUBE_SYSTEMD_UNIT_DIR = Path("/etc/systemd/system")
CUBE_ETC_DIR = Path("/etc/cube")
CUBE_DATA = Path("/data/cubelet")
# Cubelet embedded network runtime (probed by install.sh quickcheck).
CUBELET_EGRESS_DUMP_URL = "http://127.0.0.1:9998/v1/policies/dump"
CUBELET_RUNTIME_LOCKS = (
    Path("/run/cubelock.db"),
    Path("/run/cube-let.pid"),
    Path("/var/run/cubelock.db"),
    Path("/var/run/cube-let.pid"),
    Path("/run/cube-sandbox-systemd/cubelet.pid"),
    Path("/run/cube-sandbox-one-click/support-compose.lock"),
)
# Kept /data/cubelet: stale nostate-* cleanup entries delay cubelet egress binding (:9998).
CUBELET_CLEANUP_DIR = Path("/data/cubelet/cleanup")
CUBE_EGRESS_HEALTH_URL = "http://127.0.0.1:9091/admin/v1/health"
KUBEKEY_CONFIG_PATHS = (
    Path("/opt/e2b-infra/config-k8s-arm64.yaml"),
    Path("/opt/e2b-infra/config-k8s-amd64.yaml"),
)


def state_dir() -> Path:
    return Path(os.environ.get("KASANDBOX_STATE_DIR", "/var/lib/kasandbox-installer"))


def log_dir() -> Path:
    return Path(os.environ.get("KASANDBOX_LOG_DIR", "/var/log/kasandbox-installer"))


def backup_root() -> Path:
    return Path(os.environ.get("KASANDBOX_BACKUP_DIR", "/var/backups/kasandbox"))


def state_file() -> Path:
    return state_dir() / "state.json"


def legacy_state_file() -> Path:
    return state_dir() / "install.state"
