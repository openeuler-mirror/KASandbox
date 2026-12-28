"""System environment probes and small parsing helpers."""

from __future__ import annotations

import datetime as dt
import os
import re
import socket
import time
from pathlib import Path

from .errors import CliError
from .exec import output, run
from .fs import atomic_write
from .paths import CUBE_REDIS_PORT, E2B_REDIS_PORT


def e2b_redis_port(values: dict[str, str]) -> int:
    value = values.get("REDIS_PORT", "")
    if not value or value == str(CUBE_REDIS_PORT):
        return E2B_REDIS_PORT
    if not re.fullmatch(r"[0-9]{1,5}", value) or not 1 <= int(value) <= 65535:
        raise CliError("E2B REDIS_PORT 必须是 1 到 65535 的 TCP 端口")
    if int(value) == CUBE_REDIS_PORT:
        return E2B_REDIS_PORT
    return int(value)


def now_iso() -> str:
    return dt.datetime.now().astimezone().isoformat(timespec="seconds")


def os_release() -> dict[str, str]:
    values: dict[str, str] = {}
    try:
        for raw in Path("/etc/os-release").read_text(encoding="utf-8").splitlines():
            if "=" not in raw:
                continue
            key, value = raw.split("=", 1)
            values[key] = value.strip().strip('"')
    except OSError:
        pass
    return values


def platform_machine() -> str:
    return os.uname().machine


def require_root() -> None:
    if os.geteuid() != 0:
        raise CliError("安装需要 root 权限，请使用 sudo 或 root 登录")


def rpm_query(name: str) -> str:
    value = output(["env", "LC_ALL=C", "rpm", "-q", name])
    normalized = value.strip().lower()
    if (
        not value
        or "is not installed" in normalized
        or "not installed" in normalized
        or value.strip().startswith("未安装")
    ):
        return "missing"
    return value.splitlines()[0]


def rpm_query_from_file(path: Path) -> str:
    value = output(["rpm", "-qp", "--qf", "%{NAME}-%{VERSION}-%{RELEASE}.%{ARCH}", str(path)])
    return value


def directory_size_mb(path: Path) -> int:
    total = 0
    for item in path.rglob("*"):
        if item.is_file():
            try:
                total += item.stat().st_size
            except OSError:
                pass
    return total // (1024 * 1024)


_ADDRESS_CACHE: tuple[float, set[str]] | None = None


def local_addresses() -> set[str]:
    """Set of local addresses, cached for 60 seconds."""

    global _ADDRESS_CACHE
    now = time.monotonic()
    if _ADDRESS_CACHE and now - _ADDRESS_CACHE[0] < 60:
        return set(_ADDRESS_CACHE[1])
    addresses = {"127.0.0.1", "::1", socket.gethostname()}
    # ``ip -o addr`` is slow on hosts with many interfaces; read /proc/net/fib_trie instead.
    text = ""
    try:
        text = Path("/proc/net/fib_trie").read_text(encoding="utf-8", errors="ignore")
    except OSError:
        text = ""
    if text:
        # fib_trie lists every route leaf, including remote /32 routes routed via
        # another host.  Only entries whose following line says ``/32 host LOCAL``
        # are addresses assigned to this machine.
        lines = text.splitlines()
        for index, line in enumerate(lines[:-1]):
            match = re.search(r"\|--\s+([0-9]{1,3}(?:\.[0-9]{1,3}){3})\s*$", line)
            if match and "/32 host LOCAL" in lines[index + 1]:
                addresses.add(match.group(1))
    else:
        text = output(["ip", "-o", "-4", "addr", "show"], timeout=2)
        for match in re.finditer(r"inet\s+([0-9.]+)", text):
            addresses.add(match.group(1))
    route = output(["ip", "route", "get", "1.1.1.1"], timeout=1)
    match = re.search(r"\bsrc\s+([0-9.]+)", route)
    if match:
        addresses.add(match.group(1))
    _ADDRESS_CACHE = (now, set(addresses))
    return addresses


def read_env_file(path: Path) -> dict[str, str]:
    raw_values: dict[str, str] = {}
    try:
        lines = path.read_text(encoding="utf-8").splitlines()
    except OSError:
        return {}
    pattern = re.compile(r"^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)\s*$")
    for line in lines:
        match = pattern.match(line)
        if not match:
            continue
        value = match.group(2).strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in ("'", '"'):
            value = value[1:-1]
        else:
            # Strip unquoted inline comments, as in the default RPM .env.
            value = re.split(r"\s+#", value, maxsplit=1)[0].strip()
        raw_values[match.group(1)] = value

    values = dict(raw_values)
    reference = re.compile(r"\$(?:\{([A-Za-z_][A-Za-z0-9_]*)\}|([A-Za-z_][A-Za-z0-9_]*))")
    for _ in range(len(values) + 2):
        changed = False
        for key, value in list(values.items()):
            def replace(match: re.Match[str]) -> str:
                name = match.group(1) or match.group(2)
                return values.get(name, os.environ.get(name, match.group(0)))

            expanded = reference.sub(replace, value)
            if expanded != value:
                values[key] = expanded
                changed = True
        if not changed:
            break
    return values


def update_env_file(path: Path, updates: dict[str, str]) -> None:
    try:
        content = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise CliError(f"缺少 E2B 配置文件: {path}") from exc
    for key, value in updates.items():
        pattern = re.compile(rf"^(\s*(?:export\s+)?{re.escape(key)}\s*=).*$", re.MULTILINE)
        if pattern.search(content):
            # A lambda (not a replacement template) keeps backslashes in the
            # value literal, e.g. bcrypt hashes or regular expressions.
            content = pattern.sub(lambda match: match.group(1) + value, content)
        else:
            if content and not content.endswith("\n"):
                content += "\n"
            content += f"export {key}={value}\n"
    # Credentials: replace atomically and never leave a brief window readable
    # with the default umask.
    atomic_write(path, content, 0o600)




def parse_listeners(text: str) -> set[tuple[str, int]]:
    """Parse ``ss`` output into a set of ``(address, port)`` pairs (TCP/UDP both work)."""

    entries: set[tuple[str, int]] = set()
    for line in text.splitlines():
        fields = line.split()
        if len(fields) < 4:
            continue
        local = fields[3]
        address, _, port = local.rpartition(":")
        if not port.isdigit():
            continue
        address = address.strip("[]")
        entries.add((address or "*", int(port)))
    return entries


def _is_wildcard(address: str) -> bool:
    return address in ("0.0.0.0", "::", "*", "")


def listener_matches(
    entries: set[tuple[str, int]], port: int, host: str, *, loopback_aliases: bool = True
) -> bool:
    """Check whether ``host:port`` is listening (wildcard addresses match any local address)."""

    for address, entry_port in entries:
        if entry_port != port:
            continue
        if _is_wildcard(address) or address == host:
            return True
        if (
            loopback_aliases
            and host in ("127.0.0.1", "localhost")
            and address in ("127.0.0.1", "::1")
        ):
            return True
    return False


def tcp_listener_rows(port: int, host: str) -> list[str]:
    """TCP listening rows that would conflict with the given bind address, with PIDs."""

    try:
        result = run(["ss", "-Hltnp", "sport", "=", f":{port}"], timeout=5)
    except (OSError, CliError) as exc:
        raise CliError(f"无法检查 TCP 监听端口 {port}") from exc
    if result.returncode:
        raise CliError(f"无法检查 TCP 监听端口 {port}")
    rows = []
    for line in result.stdout.splitlines():
        entries = parse_listeners(line)
        if entries and (
            _is_wildcard(host)
            or listener_matches(entries, port, host, loopback_aliases=False)
        ):
            rows.append(line.strip())
    return rows


def listener_pids(row: str) -> set[str]:
    """Extract process PIDs from an ss listening row."""

    return set(re.findall(r",pid=(\d+),fd=", row))


def port_is_listening(port: int, host: str = "127.0.0.1") -> bool:
    # Prefer the kernel listener table; fall back to a connection probe.
    # Match address + port: the same port can be bound on another address.
    try:
        tcp_text = output(["ss", "-ltn"], timeout=5)
    except CliError:
        tcp_text = ""
    try:
        udp_text = output(["ss", "-lun"], timeout=5)
    except CliError:
        udp_text = ""
    if tcp_text or udp_text:
        entries = parse_listeners(tcp_text) | parse_listeners(udp_text)
        return listener_matches(entries, port, host)
    try:
        with socket.create_connection((host, port), timeout=1):
            return True
    except OSError:
        return False


def wait_for_port(port: int, timeout: float = 30) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if port_is_listening(port):
            return True
        time.sleep(0.5)
    return False
