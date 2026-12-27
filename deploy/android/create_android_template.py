#!/usr/bin/env python3
"""构建并验证 E2B Android 模板与沙箱（支持 Android 14/15/16）。

用法示例:
    # 1. 自动从 /opt/e2b-infra/.env 读取控制面 IP 与 Harbor 凭证，构建并验证 Android 14/15/16
    .venv/bin/python /opt/e2b-infra/android/create_android_template.py --versions 14 15 16

    # 2. 仅构建指定版本模板（也可通过参数覆盖 .env 中的地址或凭证）
    .venv/bin/python /opt/e2b-infra/android/create_android_template.py --versions 14 --action build

    # 3. 仅验证已有模板（创建沙箱 → 执行校验命令 → 自动销毁）
    .venv/bin/python /opt/e2b-infra/android/create_android_template.py --versions 14 15 16 --action verify
"""

import argparse
import ipaddress
import json
import os
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Dict, List, Optional, Sequence
from urllib.parse import urlsplit

SUPPORTED_VERSIONS = ("14", "15", "16")
PLACEHOLDER_DOMAINS = {"", "domain_name", "localhost"}
FALSE_VALUES = {"false", "0", "no", "off"}

_ENV_LINE_RE = re.compile(r"^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$")
_ENV_VAR_REF_RE = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)")
_SECRET_ENV_KEYS = {"HARBOR_PASSWORD", "HARBOR_PASS"}
_DESIRED_ENV_KEYS = (
    "SERVER_IP",
    "SERVER_IPS",
    "HOST_IP",
    "NODE_LOCAL_IP",
    "LOCAL_IP",
    "API_PORT",
    "PROXY_PORT",
    "ENABLE_EDGE",
    "HARBOR_HOST",
    "HARBOR_HTTPS_PORT",
    "HARBOR_PROJECT",
    "REGISTRY_PROJECT",
    "HARBOR_USERNAME",
    "HARBOR_USER",
    "HARBOR_PASSWORD",
    "HARBOR_PASS",
    "GCP_DOCKER_REPOSITORY_NAME",
    "DOMAIN_NAME",
)


def load_env_file_defaults(env_file: str, explicit: bool = False) -> Dict[str, str]:
    """纯文本只读解析 .env（去除 CRLF，不执行 shell 命令，保留密码中的 $/#，仅对非密钥字段做白名单变量展开）。"""
    p = Path(env_file)
    if not p.is_file():
        if explicit:
            print(f"[ERROR] 指定的 .env 文件不存在: {env_file}", file=sys.stderr)
            sys.exit(1)
        return {}

    try:
        text = p.read_text(encoding="utf-8", errors="replace")
    except OSError as exc:
        if explicit:
            print(f"[ERROR] 读取 .env 文件失败 ({env_file}): {exc}", file=sys.stderr)
            sys.exit(1)
        print(f"[WARN] 读取 {env_file} 失败，将改用命令行参数或环境变量: {exc}", file=sys.stderr)
        return {}

    raw_map: Dict[str, str] = {}
    for raw_line in text.splitlines():
        line = raw_line.rstrip("\r").strip()
        if not line or line.startswith("#"):
            continue
        m = _ENV_LINE_RE.match(line)
        if not m:
            continue
        key, rhs = m.group(1), m.group(2).strip()
        if not rhs:
            val = ""
        elif rhs[0] == "'":
            end = rhs.find("'", 1)
            val = rhs[1:end] if end != -1 else rhs[1:]
        elif rhs[0] == '"':
            buf: List[str] = []
            i = 1
            while i < len(rhs):
                ch = rhs[i]
                if ch == "\\" and i + 1 < len(rhs) and rhs[i + 1] in ('"', "\\"):
                    buf.append(rhs[i + 1])
                    i += 2
                    continue
                if ch == '"':
                    break
                buf.append(ch)
                i += 1
            val = "".join(buf)
        else:
            val = re.sub(r"\s+#.*$", "", rhs).strip()
        raw_map[key] = val

    def _expand_safe(k: str) -> str:
        val = raw_map.get(k, "")
        if k in _SECRET_ENV_KEYS or "$" not in val:
            return val if k in _SECRET_ENV_KEYS else val.strip()
        for _ in range(3):
            def _repl(match: re.Match) -> str:
                ref = match.group(1) or match.group(2)
                return raw_map.get(ref, match.group(0))

            new_val = _ENV_VAR_REF_RE.sub(_repl, val)
            if new_val == val:
                break
            val = new_val
        return val.strip()

    return {k: _expand_safe(k) for k in _DESIRED_ENV_KEYS}


def _bracket_if_bare_ipv6(val: str) -> str:
    try:
        ipaddress.ip_address(val)
        if ":" in val:
            return f"[{val}]"
    except ValueError:
        pass
    return val


def parse_host_port(
    raw: str,
    default_port: int,
    override_port: Optional[int] = None,
    ignore_input_port: bool = False,
) -> str:
    """规范化 host[:port] / scheme://host[:port]/path；拒绝空 host（如 ':30443'）与非法端口。"""
    val = (raw or "").strip()
    if not val:
        return ""
    if "://" not in val:
        probe = f"https://{_bracket_if_bare_ipv6(val)}"
    else:
        probe = val
    try:
        parsed = urlsplit(probe)
    except ValueError:
        return ""
    hostname = parsed.hostname
    if not hostname:
        return ""
    try:
        parsed_port = parsed.port
    except ValueError:
        return ""
    if override_port is not None:
        port = override_port
    elif ignore_input_port or parsed_port is None:
        port = default_port
    else:
        port = parsed_port
    if ":" in hostname and not hostname.startswith("["):
        hostname = f"[{hostname}]"
    return f"{hostname}:{port}"


def normalize_api_url(raw: str, default_port: int) -> str:
    """规范化控制面 API URL（支持 bare IP / IPv6 / host:port / http(s)://...）。"""
    val = (raw or "").strip()
    if not val:
        return ""
    if "://" in val:
        parsed = urlsplit(val)
        if not parsed.scheme or not parsed.hostname:
            return ""
        try:
            _ = parsed.port
        except ValueError:
            return ""
        return val.rstrip("/")
    endpoint = parse_host_port(val, default_port=default_port)
    return f"http://{endpoint}" if endpoint else ""


def resolve_harbor_endpoint(
    env_defaults: Dict[str, str],
    cli_server_ip: str,
    effective_server_ip: str,
    harbor_ip: str,
    harbor_port: Optional[int],
) -> str:
    """按 --harbor-ip > env HARBOR_HOST/REGISTRY > .env HARBOR_HOST > --server-ip > effective_server_ip > GCP_DOCKER_REPOSITORY_NAME 解析 Harbor 地址。"""
    raw_env_port = (os.getenv("HARBOR_HTTPS_PORT", "") or env_defaults.get("HARBOR_HTTPS_PORT", "")).strip()
    env_port = int(raw_env_port) if raw_env_port.isdigit() and 1 <= int(raw_env_port) <= 65535 else 30443
    default_port = harbor_port if harbor_port is not None else env_port

    candidates = [
        (harbor_ip, False),
        (os.getenv("HARBOR_HOST", "").strip(), False),
        (os.getenv("REGISTRY", "").strip(), False),
        (env_defaults.get("HARBOR_HOST", ""), False),
        (cli_server_ip, True),
        (effective_server_ip, True),
        (env_defaults.get("GCP_DOCKER_REPOSITORY_NAME", ""), False),
    ]
    for cand, ignore_port in candidates:
        endpoint = parse_host_port(
            cand,
            default_port=default_port,
            override_port=harbor_port,
            ignore_input_port=ignore_port,
        )
        if endpoint:
            return endpoint
    return ""


def parse_versions(raw_versions: Sequence[str]) -> List[str]:
    """兼容 --versions 14 15 16、--versions '14 15 16' 与 --versions 14,15,16，并校验和保序去重。"""
    result: List[str] = []
    for item in raw_versions:
        for tok in re.split(r"[\s,]+", item.strip()):
            if not tok:
                continue
            if tok not in SUPPORTED_VERSIONS:
                raise ValueError(
                    f"不支持的 Android 版本: {tok!r}（仅支持: {', '.join(SUPPORTED_VERSIONS)}）"
                )
            if tok not in result:
                result.append(tok)
    if not result:
        raise ValueError(f"--versions 不能为空（仅支持: {', '.join(SUPPORTED_VERSIONS)}）")
    return result


def _extract_host_only(raw: str) -> str:
    """从 IP / host:port / http(s)://host:port 中提取纯主机名或 IP（IPv6 自动加方括号）。"""
    val = (raw or "").strip()
    if not val:
        return ""
    probe = val if "://" in val else f"http://{_bracket_if_bare_ipv6(val)}"
    try:
        parsed = urlsplit(probe)
    except ValueError:
        return ""
    host = parsed.hostname or ""
    if not host:
        return ""
    if ":" in host and not host.startswith("["):
        return f"[{host}]"
    return host


def discover_orchestrator_nodes(
    cli_nodes: str,
    env_defaults: Dict[str, str],
    effective_server_ip: str,
) -> List[str]:
    """收集无 edge 模式下候选计算节点 IP（--orchestrator-nodes / 环境变量 / kubectl / .env）。"""
    raw_items: List[str] = []
    for src in (cli_nodes, os.getenv("ORCHESTRATOR_NODES", "")):
        if src.strip():
            raw_items.extend(re.split(r"[\s,]+", src.strip()))

    if not raw_items:
        # 多节点 K8s 集群优先通过 kubectl 获取全部节点 InternalIP（失败时静默回退 .env）
        try:
            out = subprocess.check_output(
                [
                    "kubectl",
                    "get",
                    "nodes",
                    "-o",
                    'jsonpath={.items[*].status.addresses[?(@.type=="InternalIP")].address}',
                ],
                text=True,
                stderr=subprocess.DEVNULL,
                timeout=5,
            ).strip()
            if out:
                raw_items.extend(re.split(r"[\s,]+", out))
        except Exception:
            pass

    for key in ("SERVER_IPS", "SERVER_IP", "HOST_IP", "NODE_LOCAL_IP", "LOCAL_IP"):
        val = env_defaults.get(key, "").strip()
        if val:
            raw_items.extend(re.split(r"[\s,]+", val))
    if effective_server_ip:
        raw_items.append(effective_server_ip)

    nodes: List[str] = []
    for item in raw_items:
        host = _extract_host_only(item)
        if host and host not in nodes:
            nodes.append(host)
    return nodes


def append_no_proxy(hosts: Sequence[str]) -> None:
    """将本机/集群节点 IP 追加到 NO_PROXY/no_proxy，避免 SDK 的 httpx 将内网请求发往企业代理。"""
    if not any(os.getenv(k) for k in ("HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy")):
        return
    clean_hosts = [h.strip("[]") for h in hosts if h]
    if not clean_hosts:
        return
    for env_key in ("NO_PROXY", "no_proxy"):
        existing = [x.strip() for x in os.getenv(env_key, "").split(",") if x.strip()]
        changed = False
        for h in clean_hosts:
            if h not in existing:
                existing.append(h)
                changed = True
        if changed:
            os.environ[env_key] = ",".join(existing)


def resolve_direct_orchestrator_url(
    sandbox_id: str,
    envd_port: int,
    candidate_nodes: Sequence[str],
    proxy_port: int,
    timeout_sec: float = 10.0,
) -> Optional[str]:
    """无 edge 模式下探测沙箱所在节点：向各节点 orchestrator 代理端口 (:5007) 发 /health 请求。

    说明：
    - 当集群部署为 ENABLE_EDGE=false（无 edge/client-proxy 与 *.e2b.app 域名路由）时，
      无法通过 49983-<sandbox_id>.e2b.app 访问沙箱内 envd。
    - KASandbox 的 orchestrator 在每台计算节点本地监听 :5007（SandboxProxy），在 ENVIRONMENT=local
      下原生支持通过请求头 E2b-Sandbox-Id + E2b-Sandbox-Port 将请求直接转发到本机对应沙箱的 envd；
      而 py-sdk 的 Sandbox.create() 已自动在 sandbox_headers 中携带这两个请求头。
    - 多节点集群下 Sandbox.create() 响应不返回调度节点 IP，因此这里依次探测候选节点 :5007/health，
      命中返回 2xx（200/204）的节点即为该沙箱所在宿主机。
    - 用户自行编写 SDK 代码对接无 edge 集群时，请显式设置 E2B_SANDBOX_URL：
      * flux-sandbox / K8s Pod 模式（已知 Pod IP）：E2B_SANDBOX_URL=http://<Pod_IP>:49983
      * 裸 E2B SDK 直连节点代理：E2B_SANDBOX_URL=http://<节点IP>:5007（依赖 ENVIRONMENT=local）
    """
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    headers = {
        "E2b-Sandbox-Id": sandbox_id,
        "E2b-Sandbox-Port": str(envd_port),
    }
    deadline = time.monotonic() + timeout_sec
    while True:
        for host in candidate_nodes:
            base_url = f"http://{host}:{proxy_port}"
            req = urllib.request.Request(f"{base_url}/health", headers=headers, method="GET")
            try:
                with opener.open(req, timeout=2) as resp:
                    if 200 <= resp.status < 300:
                        return base_url
            except (urllib.error.URLError, OSError, ValueError):
                continue
        if time.monotonic() >= deadline:
            return None
        time.sleep(0.5)


def _make_sandbox_url_getter(
    use_http: bool,
    direct_orchestrator_nodes: Optional[Sequence[str]] = None,
    orchestrator_proxy_port: int = 5007,
):
    resolved_cache: Dict[str, str] = {}

    def _get_sandbox_url(self, sandbox_id, sandbox_domain):
        # 若用户显式设置了 E2B_SANDBOX_URL（如 flux-sandbox 的 http://<Pod_IP>:49983），始终优先使用
        if getattr(self, "_sandbox_url", None):
            return self._sandbox_url

        # 无 edge 模式（ENABLE_EDGE=false）：绕过 *.e2b.app 域名解析，直连沙箱所在节点 orchestrator :5007
        if direct_orchestrator_nodes and not getattr(self, "debug", False):
            if sandbox_id in resolved_cache:
                return resolved_cache[sandbox_id]
            matched = resolve_direct_orchestrator_url(
                sandbox_id=sandbox_id,
                envd_port=self.envd_port,
                candidate_nodes=direct_orchestrator_nodes,
                proxy_port=orchestrator_proxy_port,
            )
            if matched:
                resolved_cache[sandbox_id] = matched
                print(
                    f"[INFO] 无 edge 模式：沙箱 {sandbox_id} 命中节点代理 {matched}",
                    flush=True,
                )
                return matched
            fallback = f"http://{direct_orchestrator_nodes[0]}:{orchestrator_proxy_port}"
            print(
                f"[WARN] 无 edge 模式：在候选节点 {list(direct_orchestrator_nodes)} 的 :{orchestrator_proxy_port} "
                f"未探测到沙箱 {sandbox_id}，回退尝试 {fallback}（可用 --orchestrator-nodes 指定全部计算节点 IP）",
                file=sys.stderr,
                flush=True,
            )
            return fallback

        scheme = "http" if (use_http or getattr(self, "debug", False)) else "https"
        return f"{scheme}://{self.get_host(sandbox_id, sandbox_domain, self.envd_port)}"

    return _get_sandbox_url


def load_and_set_env(
    api_url: str,
    config_path: str,
    config_explicit: bool,
    domain: str,
    use_http: bool,
    connection_config_cls,
    direct_orchestrator_nodes: Optional[Sequence[str]] = None,
    orchestrator_proxy_port: int = 5007,
) -> None:
    cfg_file = Path(config_path)
    env_api_key = os.getenv("E2B_API_KEY", "").strip()

    if cfg_file.exists():
        try:
            with cfg_file.open("r", encoding="utf-8") as f:
                data = json.load(f)
        except (OSError, json.JSONDecodeError) as exc:
            print(f"[ERROR] 读取或解析配置文件失败 ({config_path}): {exc}", file=sys.stderr)
            sys.exit(1)

        if not isinstance(data, dict):
            print(f"[ERROR] 配置文件格式无效（期望 JSON 对象）: {config_path}", file=sys.stderr)
            sys.exit(1)

        team_api_key = data.get("teamApiKey")
        access_token = data.get("accessToken")
        if not isinstance(team_api_key, str) or not team_api_key.strip():
            print(f"[ERROR] 配置文件中未找到有效的 teamApiKey 字段: {config_path}", file=sys.stderr)
            sys.exit(1)
        if isinstance(access_token, str) and access_token.strip():
            os.environ["E2B_ACCESS_TOKEN"] = access_token.strip()
        os.environ["E2B_API_KEY"] = team_api_key.strip()
    elif not config_explicit and env_api_key:
        os.environ["E2B_API_KEY"] = env_api_key
    else:
        print(f"[ERROR] 配置文件不存在: {config_path}", file=sys.stderr)
        sys.exit(1)

    os.environ["E2B_API_URL"] = api_url
    os.environ["E2B_DOMAIN"] = domain

    connection_config_cls.get_sandbox_url = _make_sandbox_url_getter(
        use_http=use_http,
        direct_orchestrator_nodes=direct_orchestrator_nodes,
        orchestrator_proxy_port=orchestrator_proxy_port,
    )


def build_template(
    version: str,
    template_name: str,
    image_url: str,
    harbor_user: str,
    harbor_pass: Optional[str],
    cpu_count: int,
    memory_mb: int,
    skip_cache: bool,
    template_cls,
    default_build_logger_fn,
) -> None:
    tpl = template_cls().from_image_raw(
        url=image_url,
        username=harbor_user if harbor_pass else None,
        password=harbor_pass or None,
        os_type="android",
        android_version=version,
    )

    print(
        f"[android-{version}] 开始构建模板: name={template_name}, image={image_url}, "
        f"cpu={cpu_count}, memory_mb={memory_mb}",
        flush=True,
    )
    info = template_cls.build(
        tpl,
        name=template_name,
        cpu_count=cpu_count,
        memory_mb=memory_mb,
        on_build_logs=default_build_logger_fn(),
        skip_cache=skip_cache,
    )
    tpl_id = getattr(info, "template_id", "")
    bld_id = getattr(info, "build_id", "")
    extra = f" (template_id={tpl_id}, build_id={bld_id})" if (tpl_id or bld_id) else ""
    print(f"[android-{version}] 模板构建成功: {template_name}{extra}", flush=True)


def verify_sandbox(
    version: str,
    template_name: str,
    timeout: int,
    keep_sandbox: bool,
    sandbox_cls,
) -> None:
    print(f"[android-{version}] 创建验证沙箱: template={template_name}", flush=True)
    sbx = sandbox_cls.create(template_name, timeout=timeout)
    try:
        print(f"[android-{version}] 沙箱已创建: sandbox_id={sbx.sandbox_id}", flush=True)
        rel = sbx.commands.run("getprop ro.build.version.release").stdout.strip()
        boot = sbx.commands.run("getprop sys.boot_completed").stdout.strip()
        eth1 = sbx.commands.run("ip -br addr show eth1").stdout.strip()
        print(
            f"[android-{version}] 校验结果: release={rel}, boot_completed={boot}, eth1={eth1}",
            flush=True,
        )
        if not (rel == version or rel.startswith(f"{version}.")):
            raise RuntimeError(f"期望 Android {version}，实际 ro.build.version.release={rel!r}")
        if boot != "1":
            raise RuntimeError(f"Android 系统未完成启动: sys.boot_completed={boot!r}")
        if not re.search(r"(^|[^0-9])169\.254\.0\.21([^0-9]|$)", eth1):
            raise RuntimeError(f"eth1 管理地址异常: {eth1!r}")
        print(f"[android-{version}] 沙箱验证通过!", flush=True)
    finally:
        if not keep_sandbox:
            try:
                sbx.kill()
                print(f"[android-{version}] 验证沙箱已清理: {sbx.sandbox_id}", flush=True)
            except Exception as exc:
                print(f"[WARN] 清理验证沙箱失败 ({sbx.sandbox_id}): {exc}", file=sys.stderr, flush=True)


def main() -> None:
    parser = argparse.ArgumentParser(description="构建并验证 E2B Android 模板与沙箱（支持自动读取 .env）")
    parser.add_argument(
        "--env-file",
        default=None,
        help="KASandbox 环境变量文件路径（默认: /opt/e2b-infra/.env，自动读取控制面 IP 与 Harbor 配置）",
    )
    parser.add_argument(
        "--server-ip",
        default="",
        help="E2B 控制面节点 IP 或 URL（默认读取 E2B_API_URL / E2B_CLUSTER_IP 或 .env 的 SERVER_IP/SERVER_IPS/HOST_IP/NODE_LOCAL_IP/LOCAL_IP）",
    )
    parser.add_argument(
        "--harbor-ip",
        default="",
        help="Harbor 地址或 IP（默认读取 HARBOR_HOST/REGISTRY/.env HARBOR_HOST，回退至控制面 IP）",
    )
    parser.add_argument("--harbor-port", type=int, default=None, help="Harbor HTTPS 端口（默认读取 .env 或 30443）")
    parser.add_argument(
        "--harbor-project",
        default="",
        help="Harbor 项目名（默认读取 HARBOR_PROJECT/REGISTRY_PROJECT 或 .env，回退 e2b-orchestration）",
    )
    parser.add_argument(
        "--harbor-user",
        default="",
        help="Harbor 用户名（默认读取 HARBOR_USER/HARBOR_USERNAME 或 .env，回退 admin）",
    )
    parser.add_argument(
        "--harbor-pass",
        default="",
        help="Harbor 密码（推荐通过 .env 或环境变量 HARBOR_PASS/HARBOR_PASSWORD 传入）",
    )
    parser.add_argument(
        "--image-tag",
        default="latest",
        help="OCI 镜像 tag（默认: latest，对应 android-os-<ver>:latest）",
    )
    parser.add_argument(
        "--versions",
        nargs="+",
        default=["14", "15", "16"],
        help='目标 Android 版本列表（默认: 14 15 16，同时兼容 --versions "14 15 16" 与 14,15,16）',
    )
    parser.add_argument(
        "--template-prefix",
        default="android",
        help="模板名称前缀（默认: android，对应 android14 / android15 / android16）",
    )
    parser.add_argument("--cpu", type=int, default=4, help="模板 vCPU 核数（默认: 4；需为 1 或正偶数）")
    parser.add_argument("--memory", type=int, default=8192, help="模板内存 MB（默认: 8192；需为 >=128 的偶数）")
    parser.add_argument(
        "--action",
        choices=("build", "verify", "all"),
        default="all",
        help="执行动作: build(仅构建模板) | verify(仅创建沙箱验证) | all(构建并验证，默认)",
    )
    parser.add_argument(
        "--config-path",
        default=None,
        help="E2B 配置文件路径（默认: E2B_CONFIG_PATH 或 /root/.e2b/config.json）",
    )
    parser.add_argument(
        "--domain",
        default="",
        help="E2B 域名（默认读取 E2B_DOMAIN 或非占位 .env DOMAIN_NAME，回退 e2b.app）",
    )
    parser.add_argument("--https", action="store_true", help="使用 HTTPS 连接 envd（默认 HTTP）")
    parser.add_argument(
        "--no-edge",
        action="store_true",
        help="无 edge 模式：校验沙箱时绕过 *.e2b.app，直连计算节点 orchestrator 代理端口（.env 中 ENABLE_EDGE=false 时自动开启）",
    )
    parser.add_argument(
        "--orchestrator-nodes",
        default="",
        help="无 edge 模式下候选计算节点 IP 列表（逗号或空格分隔；默认自动从 kubectl get nodes 与 .env 获取）",
    )
    parser.add_argument(
        "--orchestrator-proxy-port",
        type=int,
        default=None,
        help="无 edge 模式下 orchestrator 沙箱代理端口（默认读取 .env 的 PROXY_PORT 或 5007）",
    )
    parser.add_argument("--skip-cache", action="store_true", help="构建模板时跳过缓存")
    parser.add_argument("--timeout", type=int, default=300, help="验证沙箱超时秒数（默认: 300）")
    parser.add_argument("--keep-sandbox", action="store_true", help="验证完成后保留沙箱不自动销毁")
    args = parser.parse_args()

    try:
        versions = parse_versions(args.versions)
    except ValueError as exc:
        parser.error(str(exc))

    if args.harbor_port is not None and not (1 <= args.harbor_port <= 65535):
        parser.error(f"--harbor-port 必须在 1~65535 之间，当前: {args.harbor_port}")
    if args.orchestrator_proxy_port is not None and not (1 <= args.orchestrator_proxy_port <= 65535):
        parser.error(f"--orchestrator-proxy-port 必须在 1~65535 之间，当前: {args.orchestrator_proxy_port}")
    if args.cpu < 1 or (args.cpu > 1 and args.cpu % 2 != 0):
        parser.error(f"--cpu 必须为 1 或正偶数，当前: {args.cpu}")
    if args.memory < 128 or args.memory % 2 != 0:
        parser.error(f"--memory 必须为 >=128 的偶数，当前: {args.memory}")
    if args.timeout <= 0:
        parser.error(f"--timeout 必须为正整数，当前: {args.timeout}")
    if not args.image_tag.strip() or any(ch.isspace() for ch in args.image_tag):
        parser.error("--image-tag 不能为空且不能包含空白字符")

    try:
        from e2b import Sandbox, Template, default_build_logger
        from e2b.connection_config import ConnectionConfig
    except ImportError as exc:
        print(
            f"[ERROR] 未安装 e2b Python SDK（{exc}）。请使用 py-sdk 虚拟环境运行：\n"
            "  .venv/bin/python create_android_template.py ...",
            file=sys.stderr,
        )
        sys.exit(1)

    env_file = args.env_file if args.env_file is not None else os.getenv("E2B_ENV_FILE", "/opt/e2b-infra/.env")
    env_defaults = load_env_file_defaults(env_file, explicit=args.env_file is not None)

    raw_api_port = (os.getenv("API_PORT", "") or env_defaults.get("API_PORT", "")).strip()
    api_port = int(raw_api_port) if raw_api_port.isdigit() and 1 <= int(raw_api_port) <= 65535 else 3000

    server_ips_raw = env_defaults.get("SERVER_IPS", "").strip()
    first_server_ip = re.split(r"[\s,]+", server_ips_raw)[0].strip() if server_ips_raw else ""
    env_server_ip = (
        env_defaults.get("SERVER_IP", "").strip()
        or first_server_ip
        or env_defaults.get("HOST_IP", "").strip()
        or env_defaults.get("NODE_LOCAL_IP", "").strip()
        or env_defaults.get("LOCAL_IP", "").strip()
        or ""
    )
    cli_server_ip = args.server_ip.strip()
    env_api_url = os.getenv("E2B_API_URL", "").strip()
    effective_server_ip = cli_server_ip or os.getenv("E2B_CLUSTER_IP", "").strip() or env_server_ip

    if cli_server_ip:
        api_url = normalize_api_url(cli_server_ip, default_port=api_port)
    elif env_api_url:
        api_url = normalize_api_url(env_api_url, default_port=api_port)
    else:
        api_url = normalize_api_url(effective_server_ip, default_port=api_port)

    if not api_url:
        parser.error(f"无法从 {env_file} 或环境变量解析控制面地址，请显式传入 --server-ip")

    harbor_endpoint = ""
    harbor_project = ""
    harbor_user = ""
    harbor_pass = ""
    if args.action in ("build", "all"):
        harbor_endpoint = resolve_harbor_endpoint(
            env_defaults=env_defaults,
            cli_server_ip=cli_server_ip,
            effective_server_ip=effective_server_ip,
            harbor_ip=args.harbor_ip.strip(),
            harbor_port=args.harbor_port,
        )
        if not harbor_endpoint:
            parser.error(f"无法从 {env_file} 解析 Harbor 地址，请显式传入 --harbor-ip")

        harbor_project = (
            args.harbor_project.strip()
            or os.getenv("HARBOR_PROJECT", "").strip()
            or os.getenv("REGISTRY_PROJECT", "").strip()
            or env_defaults.get("HARBOR_PROJECT", "").strip()
            or env_defaults.get("REGISTRY_PROJECT", "").strip()
            or "e2b-orchestration"
        )
        harbor_user = (
            args.harbor_user.strip()
            or os.getenv("HARBOR_USER", "").strip()
            or os.getenv("HARBOR_USERNAME", "").strip()
            or env_defaults.get("HARBOR_USERNAME", "").strip()
            or env_defaults.get("HARBOR_USER", "").strip()
            or "admin"
        )
        harbor_pass = (
            args.harbor_pass
            or os.getenv("HARBOR_PASS", "")
            or os.getenv("HARBOR_PASSWORD", "")
            or env_defaults.get("HARBOR_PASSWORD", "")
            or env_defaults.get("HARBOR_PASS", "")
            or ""
        )

    env_domain = env_defaults.get("DOMAIN_NAME", "").strip()
    if env_domain.lower() in PLACEHOLDER_DOMAINS:
        env_domain = ""
    domain = args.domain.strip() or os.getenv("E2B_DOMAIN", "").strip() or env_domain or "e2b.app"

    enable_edge_raw = (os.getenv("ENABLE_EDGE", "") or env_defaults.get("ENABLE_EDGE", "")).strip().lower()
    no_edge_mode = args.no_edge or bool(args.orchestrator_nodes.strip()) or (enable_edge_raw in FALSE_VALUES)

    raw_proxy_port = (os.getenv("PROXY_PORT", "") or env_defaults.get("PROXY_PORT", "")).strip()
    default_proxy_port = int(raw_proxy_port) if raw_proxy_port.isdigit() and 1 <= int(raw_proxy_port) <= 65535 else 5007
    orchestrator_proxy_port = args.orchestrator_proxy_port or default_proxy_port

    direct_nodes: Optional[List[str]] = None
    if no_edge_mode and args.action in ("verify", "all") and not os.getenv("E2B_SANDBOX_URL", "").strip():
        direct_nodes = discover_orchestrator_nodes(
            cli_nodes=args.orchestrator_nodes,
            env_defaults=env_defaults,
            effective_server_ip=effective_server_ip,
        )
        if not direct_nodes:
            parser.error("无 edge 模式下无法解析候选计算节点 IP，请显式传入 --orchestrator-nodes")
        append_no_proxy([_extract_host_only(api_url), *direct_nodes])
        print(
            f"[INFO] 检测到无 edge 模式（ENABLE_EDGE=false/--no-edge），沙箱校验将直连节点代理 "
            f":{orchestrator_proxy_port}（候选节点: {', '.join(direct_nodes)}）",
            flush=True,
        )
    else:
        append_no_proxy([_extract_host_only(api_url)])

    config_explicit = args.config_path is not None
    config_path = args.config_path if config_explicit else os.getenv("E2B_CONFIG_PATH", "/root/.e2b/config.json")

    load_and_set_env(
        api_url=api_url,
        config_path=config_path,
        config_explicit=config_explicit,
        domain=domain,
        use_http=not args.https,
        connection_config_cls=ConnectionConfig,
        direct_orchestrator_nodes=direct_nodes,
        orchestrator_proxy_port=orchestrator_proxy_port,
    )

    if args.action in ("build", "all") and not harbor_pass:
        print(f"[WARN] 未在参数、环境变量或 {env_file} 中检测到 Harbor 密码，将按匿名/公开仓库拉取。", flush=True)

    try:
        for ver in versions:
            template_name = f"{args.template_prefix}{ver}"
            if args.action in ("build", "all"):
                image_url = f"{harbor_endpoint}/{harbor_project}/android-os-{ver}:{args.image_tag.strip()}"
                build_template(
                    version=ver,
                    template_name=template_name,
                    image_url=image_url,
                    harbor_user=harbor_user,
                    harbor_pass=harbor_pass or None,
                    cpu_count=args.cpu,
                    memory_mb=args.memory,
                    skip_cache=args.skip_cache,
                    template_cls=Template,
                    default_build_logger_fn=default_build_logger,
                )
            if args.action in ("verify", "all"):
                verify_sandbox(
                    version=ver,
                    template_name=template_name,
                    timeout=args.timeout,
                    keep_sandbox=args.keep_sandbox,
                    sandbox_cls=Sandbox,
                )
    except KeyboardInterrupt:
        print("\n[WARN] 用户中断执行。", file=sys.stderr, flush=True)
        sys.exit(130)
    except Exception as exc:
        print(f"[ERROR] 执行失败: {exc}", file=sys.stderr, flush=True)
        sys.exit(1)


if __name__ == "__main__":
    main()
