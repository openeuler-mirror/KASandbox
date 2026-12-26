"""Sandbox inventory and host load for the manager's monitor page."""

from __future__ import annotations

import json
import os
import time
from dataclasses import dataclass, field, replace
from pathlib import Path

from ..core.errors import CliError
from ..core.exec import run
from ..core.inventory import local_inventory
from ..core.paths import CUBE_API_PORT
from .template_e2b import api_base as e2b_api_base

#: Sandbox states considered ready.
READY_STATES = frozenset({"running", "ready"})


@dataclass(frozen=True)
class SandboxRow:
    sandbox_id: str
    alias: str
    template_id: str
    state: str
    cpu: int
    memory_mb: int
    disk_mb: int
    started_at: str
    stack: str = ""

    @property
    def ready(self) -> bool:
        return self.state.lower() in READY_STATES


@dataclass(frozen=True)
class LoadInfo:
    load1: float = 0.0
    load5: float = 0.0
    load15: float = 0.0
    cores: int = 0
    cpu_percent: float = 0.0
    memory_used_mb: int = 0
    memory_total_mb: int = 0
    disk_free_gb: float = 0.0
    disk_total_gb: float = 0.0
    hugepages_total: int = 0
    hugepages_free: int = 0
    hugepage_size_kb: int = 0
    disk_read_mbps: float = 0.0
    disk_write_mbps: float = 0.0

    @property
    def memory_percent(self) -> int:
        if not self.memory_total_mb:
            return 0
        return round(self.memory_used_mb * 100 / self.memory_total_mb)


@dataclass(frozen=True)
class SandboxSnapshot:
    stack: str
    rows: tuple[SandboxRow, ...] = ()
    load: LoadInfo = field(default_factory=LoadInfo)
    error: str = ""

    @property
    def total(self) -> int:
        return len(self.rows)

    @property
    def ready(self) -> int:
        return sum(1 for row in self.rows if row.ready)

    @property
    def by_state(self) -> dict[str, int]:
        counts: dict[str, int] = {}
        for row in self.rows:
            key = (row.state or "unknown").lower()
            counts[key] = counts.get(key, 0) + 1
        return counts

    @property
    def by_stack(self) -> dict[str, int]:
        counts: dict[str, int] = {}
        for row in self.rows:
            key = (row.stack or self.stack or "unknown").upper()
            counts[key] = counts.get(key, 0) + 1
        return counts

    @property
    def allocated_cpu(self) -> int:
        return sum(row.cpu for row in self.rows)

    @property
    def allocated_memory_mb(self) -> int:
        return sum(row.memory_mb for row in self.rows)


def _parse_row(item: dict, stack: str = "") -> SandboxRow | None:
    sandbox_id = str(item.get("sandboxID") or item.get("sandboxId") or item.get("id") or "")
    if not sandbox_id:
        return None
    return SandboxRow(
        sandbox_id=sandbox_id,
        alias=str(item.get("alias") or item.get("templateAlias") or ""),
        template_id=str(item.get("templateID") or item.get("templateId") or ""),
        state=str(item.get("state") or item.get("status") or "unknown"),
        cpu=int(item.get("cpuCount") or item.get("cpu_count") or 0),
        memory_mb=int(item.get("memoryMB") or item.get("memory_mb") or 0),
        disk_mb=int(item.get("diskSizeMB") or item.get("disk_size_mb") or 0),
        started_at=str(item.get("startedAt") or item.get("started_at") or ""),
        stack=stack,
    )


def parse_sandboxes(payload: str, stack: str = "") -> tuple[SandboxRow, ...]:
    """Parse the ``/sandboxes`` response; tolerate wrapped payloads."""

    try:
        data = json.loads(payload) if payload.strip() else []
    except json.JSONDecodeError as exc:
        raise CliError(f"沙箱列表不是 JSON: {payload[:120]}") from exc
    if isinstance(data, dict):
        for key in ("sandboxes", "data", "items"):
            if isinstance(data.get(key), list):
                data = data[key]
                break
    if not isinstance(data, list):
        return ()
    rows = [
        row
        for row in (_parse_row(item, stack) for item in data if isinstance(item, dict))
        if row
    ]
    return tuple(rows)


def list_sandboxes() -> tuple[SandboxRow, ...]:
    base, key = e2b_api_base()
    if not key:
        raise CliError(
            "缺少 E2B Team API Key（/root/.e2b/config.json 的 teamApiKey 或 .env 的 E2B_API_KEY）"
        )
    result = run(
        ["curl", "-sS", "-m", "15", "-H", f"X-API-Key: {key}", f"{base}/sandboxes"],
        timeout=20,
    )
    if result.returncode != 0:
        raise CliError(f"获取沙箱列表失败: {(result.stderr or '').strip()[:160]}")
    return parse_sandboxes(result.stdout or "", "e2b")


def _cube_base() -> str:
    return f"http://127.0.0.1:{CUBE_API_PORT}"


def cube_template_names() -> dict[str, str]:
    """Map ``templateID`` to a readable name; return an empty map on failure."""

    result = run(["curl", "-sS", "-m", "10", f"{_cube_base()}/templates"], timeout=15)
    if result.returncode != 0:
        return {}
    try:
        data = json.loads(result.stdout or "[]")
    except json.JSONDecodeError:
        return {}
    if isinstance(data, dict):
        data = data.get("templates") or data.get("data") or []
    names: dict[str, str] = {}
    for item in data if isinstance(data, list) else []:
        if not isinstance(item, dict):
            continue
        template_id = str(item.get("templateID") or item.get("templateId") or "")
        if not template_id:
            continue
        image = str(item.get("imageInfo") or item.get("image") or "")
        names[template_id] = image.rsplit("/", 1)[-1] if image else template_id[:12]
    return names


def list_cube_sandboxes() -> tuple[SandboxRow, ...]:
    """Return Cube sandboxes; its ``GET /sandboxes`` needs no token."""

    result = run(["curl", "-sS", "-m", "10", f"{_cube_base()}/sandboxes"], timeout=15)
    if result.returncode != 0:
        raise CliError(f"获取 Cube 沙箱列表失败: {(result.stderr or '').strip()[:160]}")
    rows = parse_sandboxes(result.stdout or "", "cube")
    if any(not row.alias for row in rows):
        names = cube_template_names()
        rows = tuple(
            replace(row, alias=names.get(row.template_id, row.template_id[:12]))
            if not row.alias
            else row
            for row in rows
        )
    return rows


def list_agentenv_sandboxes() -> tuple[SandboxRow, ...]:
    """Return AgentENV sandboxes from ``aenv list --output json``."""

    try:
        result = run(["aenv", "list", "--output", "json"], timeout=60)
    except OSError as exc:
        raise CliError(f"aenv 不可用: {exc}") from exc
    if result.returncode != 0:
        detail = ((result.stdout or "") + (result.stderr or "")).strip()
        raise CliError(f"aenv list 失败: {detail[-300:] or '无输出'}")
    return parse_sandboxes(result.stdout or "", "agentenv")


#: Previous samples for rate calculations without blocking.
_cpu_sample: tuple[float, int, int] | None = None
_disk_sample: tuple[float, int, int] | None = None
_inventory_sample: tuple[float, dict] | None = None
_INVENTORY_TTL = 10.0


def _read_cpu_totals() -> tuple[int, int]:
    try:
        parts = Path("/proc/stat").read_text(encoding="utf-8").splitlines()[0].split()[1:]
        values = [int(value) for value in parts[:8]]
    except (OSError, ValueError, IndexError):
        return (0, 0)
    idle = values[3] + (values[4] if len(values) > 4 else 0)
    return (sum(values), idle)


def _cpu_percent() -> float:
    """CPU utilisation from the delta since the previous call (never blocks)."""

    global _cpu_sample
    total, idle = _read_cpu_totals()
    now = time.monotonic()
    prev, _cpu_sample = _cpu_sample, (now, total, idle)
    if not total or prev is None:
        return 0.0
    total_delta = total - prev[1]
    idle_delta = idle - prev[2]
    if total_delta <= 0:
        return 0.0
    return round(max(0.0, min(100.0, 100 * (1 - idle_delta / total_delta))), 1)


def _read_disk_sectors() -> tuple[int, int]:
    stats = Path("/proc/diskstats")
    try:
        whole = {entry.name for entry in Path("/sys/block").iterdir()}
    except OSError:
        whole = set()

    read = write = 0
    try:
        lines = stats.read_text(encoding="utf-8").splitlines()
    except OSError:
        return 0, 0
    for line in lines:
        fields = line.split()
        if len(fields) < 10:
            continue
        name = fields[2]
        if whole and name not in whole:
            continue
        if name.startswith(("loop", "ram", "zram")):
            continue
        try:
            read += int(fields[5])   # sectors read
            write += int(fields[9])  # sectors written
        except ValueError:
            continue
    return read, write


def _disk_io() -> tuple[float, float]:
    """Read/write throughput (MB/s) from the delta since the previous call."""

    global _disk_sample
    read_sectors, write_sectors = _read_disk_sectors()
    now = time.monotonic()
    prev, _disk_sample = _disk_sample, (now, read_sectors, write_sectors)
    if prev is None:
        return (0.0, 0.0)
    elapsed = now - prev[0]
    if elapsed <= 0:
        return (0.0, 0.0)
    scale = 512 / elapsed / 1_000_000
    return (
        max(0.0, (read_sectors - prev[1]) * scale),
        max(0.0, (write_sectors - prev[2]) * scale),
    )


def _inventory(ttl: float = _INVENTORY_TTL) -> dict:
    """Cache slow host inventory data."""

    global _inventory_sample
    now = time.monotonic()
    if _inventory_sample is not None and now - _inventory_sample[0] < ttl:
        return _inventory_sample[1]
    data = local_inventory(())
    _inventory_sample = (now, data)
    return data


#: Prime the CPU baseline so the first frame reports real utilisation.
_cpu_sample = (time.monotonic(), *_read_cpu_totals())


def node_load() -> LoadInfo:
    """Return host load: load average, CPU, memory, disk, and hugepages."""

    try:
        load1, load5, load15 = os.getloadavg()
    except OSError:
        load1 = load5 = load15 = 0.0
    inventory = _inventory()
    try:
        memory_total = int(inventory.get("memory_mb") or 0)
        disk_total = int(inventory.get("disk_total_mb") or 0)
        disk_free = int(inventory.get("disk_free_mb") or 0)
    except ValueError:
        memory_total = disk_total = disk_free = 0
    used = 0
    try:
        meminfo = Path("/proc/meminfo").read_text(encoding="utf-8")
        values = {
            line.split(":", 1)[0]: int(line.split(":", 1)[1].split()[0])
            for line in meminfo.splitlines()
            if ":" in line
        }
        if "MemAvailable" in values:
            used = max(0, (values.get("MemTotal", 0) - values["MemAvailable"]) // 1024)
    except (OSError, ValueError):
        used = 0
    try:
        cores = int(inventory.get("cpu") or 0)
    except ValueError:
        cores = 0
    # Do not sample disk throughput per frame; _disk_io takes ~0.2s and is unused by the UI.
    return LoadInfo(
        load1=load1,
        load5=load5,
        load15=load15,
        cores=cores,
        cpu_percent=_cpu_percent(),
        memory_used_mb=used,
        memory_total_mb=memory_total,
        disk_free_gb=round(disk_free / 1024, 1),
        disk_total_gb=round(disk_total / 1024, 1),
        hugepages_total=int(inventory.get("hugepages_total") or 0),
        hugepages_free=int(inventory.get("hugepages_free") or 0),
        hugepage_size_kb=int(inventory.get("hugepages_size_kb") or 0),
    )


def snapshot(stack: str = "e2b") -> SandboxSnapshot:
    """Collect one monitor frame; never raises, failures land in ``error``."""

    load = node_load()
    listers = {
        "e2b": list_sandboxes,
        "cube": list_cube_sandboxes,
        "agentenv": list_agentenv_sandboxes,
    }
    if stack == "all":
        order = ["e2b", "cube", "agentenv"]
    elif stack in listers:
        order = [stack]
    else:
        return SandboxSnapshot(
            stack=stack, load=load, error=f"未知栈 {stack}，仅支持 e2b / cube / agentenv / all"
        )
    rows: list[SandboxRow] = []
    errors: list[str] = []
    for name in order:
        try:
            rows.extend(listers[name]())
        except CliError as exc:
            errors.append(f"{name.upper()}: {exc}")
    # The ALL view is an overview; one unavailable backend must not fail the whole block.
    if stack == "all":
        error = ""
    else:
        # Single-stack views keep only the first line of a multi-line error.
        error = "; ".join(errors)
        error = error.splitlines()[0][:200] if error else ""
    return SandboxSnapshot(stack=stack, rows=tuple(rows), load=load, error=error)
