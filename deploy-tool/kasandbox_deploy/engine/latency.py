"""E2B sandbox creation latency benchmark (serial and concurrent)."""

from __future__ import annotations

import importlib.util
import json
import os
import re
import threading
import time
import urllib.error
import urllib.request
from datetime import datetime
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field

from ..core.errors import CliError
from ..core.paths import E2B_API_PORT
from .template_e2b import team_api_key

def _bench_int(name: str, default: int) -> int:
    try:
        return int(os.environ.get(name, default))
    except (TypeError, ValueError):
        return default


#: Benchmark template spec (2 vCPU / 2048 MiB); override via env vars.
BENCH_CPU_COUNT = _bench_int("KASANDBOX_BENCH_CPU_COUNT", 2)
BENCH_MEMORY_MB = _bench_int("KASANDBOX_BENCH_MEMORY_MB", 2048)
#: Pin the template under test, bypassing automatic selection.
BENCH_TEMPLATE_ENV = "KASANDBOX_BENCH_TEMPLATE"
#: OS family for the benchmark template; cross-family comparison is meaningless.
BENCH_TEMPLATE_FAMILY = os.environ.get("KASANDBOX_BENCH_TEMPLATE_FAMILY", "openeuler")

SERIAL_ROUNDS = 100
CONCURRENT_WORKERS = 100
CONCURRENT_ROUNDS = 5
#: Timeout for a single create/delete request (seconds).
REQUEST_TIMEOUT = 180


_ISO_RE = re.compile(
    r"(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d+))?(Z|[+-]\d{2}:\d{2})?"
)


def _parse_epoch(text: str) -> float | None:
    """Parse an ISO timestamp, truncating nanoseconds to microseconds."""

    match = _ISO_RE.match((text or "").strip())
    if not match:
        return None
    base, fraction, zone = match.group(1), match.group(2) or "0", match.group(3) or "Z"
    micro = (fraction + "000000")[:6]
    suffix = "+00:00" if zone == "Z" else zone
    try:
        return datetime.fromisoformat(f"{base}.{micro}{suffix}").timestamp()
    except ValueError:
        return None


def _base_url() -> str:
    return f"http://127.0.0.1:{E2B_API_PORT}"


def sdk_available() -> bool:
    """Return whether the e2b SDK is available."""

    return importlib.util.find_spec("e2b") is not None


def _template_items() -> list[dict]:
    """Return template records with cpuCount and memoryMB."""

    request = urllib.request.Request(
        f"{_base_url()}/templates",
        headers={"X-API-Key": team_api_key()},
        method="GET",
    )
    try:
        with urllib.request.urlopen(request, timeout=REQUEST_TIMEOUT) as response:
            payload = json.loads(response.read() or b"[]")
    except (urllib.error.URLError, OSError, ValueError) as exc:
        raise CliError(f"Cannot list E2B templates: {exc}") from exc
    items = payload if isinstance(payload, list) else (
        payload.get("templates") or payload.get("items") or []
    )
    return [item for item in items if isinstance(item, dict)]


def pick_bench_template() -> tuple[str, float | None, float | None, str]:
    """Pick a READY 2 vCPU / 2048 MiB template from the configured OS family."""

    override = os.environ.get(BENCH_TEMPLATE_ENV, "").strip()
    if override:
        return override, None, None, "由 KASANDBOX_BENCH_TEMPLATE 指定"

    def spec(item: dict) -> tuple[float, float]:
        try:
            return float(item.get("cpuCount") or 0), float(item.get("memoryMB") or 0)
        except (TypeError, ValueError):
            return 0.0, 0.0

    def fresh(item: dict) -> str:
        return str(item.get("updatedAt") or item.get("createdAt") or "")

    def aliases(item: dict) -> str:
        value = item.get("aliases") or item.get("alias") or ""
        if isinstance(value, list):
            return " ".join(str(part) for part in value).lower()
        return str(value).lower()

    def same_family(item: dict) -> bool:
        return BENCH_TEMPLATE_FAMILY in aliases(item)

    ready = [
        item
        for item in _template_items()
        if str(item.get("buildStatus") or item.get("status") or "").lower()
        in ("ready", "running")
        and str(item.get("templateID") or item.get("templateId") or "")
    ]
    if not ready:
        raise CliError("E2B 没有 READY 模板；先建一个 2 vCPU / 2048 MiB 的模板")
    ready.sort(key=fresh, reverse=True)

    exact_spec = (float(BENCH_CPU_COUNT), float(BENCH_MEMORY_MB))
    family = [item for item in ready if same_family(item)]
    if not family:
        others = ", ".join(
            str(item.get("aliases") or item.get("alias") or item.get("templateID"))
            for item in ready[:4]
        )
        raise CliError(
            f"E2B 没有 {BENCH_TEMPLATE_FAMILY} 模板，基准不跨 OS 族比较"
            f"（现有：{others or '无'}）；先建一个 2 vCPU / 2048 MiB 的 "
            f"{BENCH_TEMPLATE_FAMILY} 模板，或用 KASANDBOX_BENCH_TEMPLATE 指定"
        )
    # Prefer 2c2g within the family; otherwise use the newest READY template.
    chosen = next((item for item in family if spec(item) == exact_spec), family[0])
    template_id = str(chosen.get("templateID") or chosen.get("templateId") or "")
    cpu, mem = spec(chosen)
    if cpu and mem:
        note = f"{cpu:g} vCPU / {mem:g} MiB"
        if (cpu, mem) != exact_spec:
            note += "，非基准 2c2g"
    else:
        note = "规格未声明（模板未上报 cpuCount/memoryMB）"
    return template_id, cpu or None, mem or None, note


def percentile(ordered: list[float], pct: float) -> float | None:
    """Return a linearly interpolated percentile; input must be ascending."""

    if not ordered:
        return None
    if len(ordered) == 1:
        return ordered[0]
    index = (len(ordered) - 1) * pct / 100
    lower = int(index)
    upper = min(lower + 1, len(ordered) - 1)
    weight = index - lower
    return ordered[lower] * (1 - weight) + ordered[upper] * weight


def latency_stats(samples_ms: list[float]) -> dict[str, float | None]:
    """Return avg / p50 / p95 / max in milliseconds, rounded to one decimal."""

    ordered = sorted(samples_ms)

    def _r(value: float | None) -> float | None:
        return round(value, 1) if value is not None else None

    return {
        "n": len(ordered),
        "avg": _r(sum(ordered) / len(ordered)) if ordered else None,
        "p50": _r(percentile(ordered, 50)),
        "p95": _r(percentile(ordered, 95)),
        "max": _r(ordered[-1] if ordered else None),
    }


@dataclass
class LatencyScenario:
    label: str
    samples_ms: list[float] = field(default_factory=list)
    #: Server-side latency: startedAt minus request send time.
    server_samples_ms: list[float] = field(default_factory=list)
    #: Destroy timings for the batch after creation.
    destroy_ms: list[float] = field(default_factory=list)
    errors: int = 0
    wall_ms: float = 0.0

    def stats(self) -> dict[str, float | None]:
        return latency_stats(self.samples_ms)

    def server_stats(self) -> dict[str, float | None]:
        return latency_stats(self.server_samples_ms)

    def destroy_stats(self) -> dict[str, float | None]:
        return latency_stats(self.destroy_ms)


class LatencyJob:
    """Run serial and concurrent latency tests in the background."""

    def __init__(
        self,
        template_id: str,
        *,
        serial_rounds: int = SERIAL_ROUNDS,
        concurrent_workers: int = CONCURRENT_WORKERS,
        concurrent_rounds: int = CONCURRENT_ROUNDS,
        timeout: int = 3600,
        use_sdk: bool | None = None,
        cpu: float | None = None,
        mem: float | None = None,
        spec_note: str = "",
    ) -> None:
        self.template_id = template_id
        #: Use the SDK when available; otherwise fall back to HTTP.
        self.use_sdk = sdk_available() if use_sdk is None else bool(use_sdk) and sdk_available()
        self.cpu = cpu
        self.mem = mem
        self.spec_note = spec_note
        self._handles: dict[str, object] = {}
        #: Request send time per sample, used to read back startedAt.
        self._request_walls: dict[str, float] = {}
        self._sdk_ready = False
        self.serial_rounds = max(1, serial_rounds)
        self.concurrent_workers = max(1, concurrent_workers)
        self.concurrent_rounds = max(1, concurrent_rounds)
        self.timeout = timeout
        self.serial = LatencyScenario("SERIAL")
        self.concurrent = LatencyScenario("CONCURRENT")
        self.phase = "serial"          # serial / concurrent / destroy / done / cancelled
        self.phase_done = 0
        self.phase_total = self.serial_rounds
        self.error = ""
        self._cancel = threading.Event()
        self._lock = threading.Lock()

    # SDK
    def _sdk_create(self) -> object:
        """Create a sandbox with the e2b SDK."""

        os.environ.setdefault("E2B_API_URL", _base_url())
        os.environ.setdefault("E2B_HTTP_SSL", "false")
        os.environ.setdefault("E2B_DOMAIN", "e2b.app")
        os.environ.setdefault("E2B_API_KEY", team_api_key())
        if not self._sdk_ready:
            from e2b import Sandbox  # noqa: PLC0415 - optional dependency

            self._Sandbox = Sandbox
            self._sdk_ready = True
        return self._Sandbox.create(self.template_id, timeout=self.timeout)

    # HTTP
    def _create_once(self) -> tuple[float, float | None, str]:
        """Create one sandbox; return (client ms, server ms, sandbox_id)."""

        payload = json.dumps({"templateID": self.template_id, "timeout": self.timeout})
        request = urllib.request.Request(
            f"{_base_url()}/sandboxes",
            data=payload.encode("utf-8"),
            headers={"X-API-Key": team_api_key(), "Content-Type": "application/json"},
            method="POST",
        )
        request_wall = time.time()
        started = time.perf_counter()
        if self.use_sdk:
            try:
                sandbox = self._sdk_create()
            except Exception as exc:  # noqa: BLE001 - SDK exception types vary
                raise CliError(f"Sandbox.create failed: {exc}") from exc
            elapsed_ms = (time.perf_counter() - started) * 1000
            sandbox_id = str(getattr(sandbox, "sandbox_id", "") or "")
            if not sandbox_id:
                raise CliError("Sandbox.create returned no sandbox_id")
            self._handles[sandbox_id] = sandbox
        else:
            with urllib.request.urlopen(request, timeout=REQUEST_TIMEOUT) as response:
                body = json.loads(response.read() or b"{}")
            elapsed_ms = (time.perf_counter() - started) * 1000
            sandbox_id = str(body.get("sandboxID") or body.get("sandboxId") or "")
            if not sandbox_id:
                raise CliError(str(body.get("message") or "create returned no sandboxID"))
        # Read back server timing after the batch to avoid an extra GET per creation.
        self._request_walls[sandbox_id] = request_wall
        return elapsed_ms, None, sandbox_id

    def _collect_server(self, ids: list[str], scenario: LatencyScenario) -> None:
        """Read back startedAt after the batch, outside the timing window."""

        for sandbox_id in ids:
            request_wall = self._request_walls.pop(sandbox_id, None)
            if request_wall is None:
                continue
            server_ms = self._server_ms(sandbox_id, request_wall)
            if server_ms is not None:
                with self._lock:
                    scenario.server_samples_ms.append(server_ms)

    def _server_ms(self, sandbox_id: str, request_wall: float) -> float | None:
        """Return server-side latency in ms from the sandbox's ``startedAt``."""

        request = urllib.request.Request(
            f"{_base_url()}/sandboxes/{sandbox_id}",
            headers={"X-API-Key": team_api_key()},
            method="GET",
        )
        try:
            with urllib.request.urlopen(request, timeout=REQUEST_TIMEOUT) as response:
                detail = json.loads(response.read() or b"{}")
        except (urllib.error.URLError, OSError, ValueError):
            return None
        started_at = _parse_epoch(str(detail.get("startedAt") or ""))
        if started_at is None:
            return None
        server_ms = (started_at - request_wall) * 1000
        return server_ms if server_ms >= 0 else None

    def _destroy(self, ids: list[str], scenario: LatencyScenario) -> None:
        """Destroy the batch together and record each deletion time."""

        if not ids:
            return
        for sandbox_id in ids:
            started = time.perf_counter()
            if self._kill_one(sandbox_id):
                with self._lock:
                    scenario.destroy_ms.append((time.perf_counter() - started) * 1000)

    def _kill_one(self, sandbox_id: str) -> bool:
        sandbox = self._handles.pop(sandbox_id, None)
        if sandbox is not None:
            try:
                sandbox.kill()
                return True
            except Exception:  # noqa: BLE001 - do not abort the batch
                pass
        request = urllib.request.Request(
            f"{_base_url()}/sandboxes/{sandbox_id}",
            headers={"X-API-Key": team_api_key()},
            method="DELETE",
        )
        try:
            urllib.request.urlopen(request, timeout=REQUEST_TIMEOUT).read()
            return True
        except (urllib.error.URLError, OSError):
            return False

    def _delete_ids(self, ids: list[str]) -> None:
        """Delete sandboxes directly without timing."""

        if not ids:
            return

        def delete_one(sandbox_id: str) -> None:
            request = urllib.request.Request(
                f"{_base_url()}/sandboxes/{sandbox_id}",
                headers={"X-API-Key": team_api_key()},
                method="DELETE",
            )
            try:
                urllib.request.urlopen(request, timeout=REQUEST_TIMEOUT).read()
            except (urllib.error.URLError, OSError):
                pass

        with ThreadPoolExecutor(max_workers=min(16, len(ids))) as pool:
            list(pool.map(delete_one, ids))

    # Control
    def cancel(self) -> None:
        self._cancel.set()

    @property
    def cancelled(self) -> bool:
        return self._cancel.is_set()

    def scenario(self, name: str) -> LatencyScenario:
        """Return the scenario for a test item name."""

        return {
            "serial": self.serial,
            "concurrent": self.concurrent,
        }.get(name, LatencyScenario(name))


    def _progress(self, on_progress, sample: float | None = None) -> None:
        if on_progress is not None:
            on_progress(self.phase, self.phase_done, self.phase_total, sample)

    # Scenarios
    def _run_serial(self, on_progress) -> None:
        self.phase = "serial"
        self.phase_done = 0
        self.phase_total = self.serial_rounds
        started = time.perf_counter()
        created: list[str] = []
        for _ in range(self.serial_rounds):
            if self.cancelled:
                break
            sample: float | None = None
            try:
                elapsed_ms, server_ms, sandbox_id = self._create_once()
                sample = elapsed_ms
                with self._lock:
                    self.serial.samples_ms.append(elapsed_ms)
                    if server_ms is not None:      # Server sample supplied by the stub/compat path.
                        self.serial.server_samples_ms.append(server_ms)
                created.append(sandbox_id)
            except (CliError, urllib.error.URLError, OSError, ValueError):
                with self._lock:
                    self.serial.errors += 1
            self.phase_done += 1
            self._progress(on_progress, sample)
        self._collect_server(created, self.serial)
        # Destroy after creation, matching the reference create-kill metric.
        self.phase = "destroy"
        self._progress(on_progress, None)
        self._destroy(created, self.serial)
        self.serial.wall_ms = (time.perf_counter() - started) * 1000

    def _run_concurrent_round(
        self, workers: int
    ) -> tuple[list[float], list[float], int]:
        """Run one concurrent round; return (client, server, errors)."""

        barrier = threading.Barrier(workers)
        results: list[tuple[float, float | None, str]] = []
        errors = 0

        def task() -> None:
            nonlocal errors
            try:
                barrier.wait(timeout=30)
            except threading.BrokenBarrierError:
                errors += 1
                return
            try:
                results.append(self._create_once())
            except (CliError, urllib.error.URLError, OSError, ValueError):
                errors += 1

        with ThreadPoolExecutor(max_workers=workers) as pool:
            list(pool.map(lambda _: task(), range(workers)))
        completed = [sandbox_id for _, _, sandbox_id in results]
        self._collect_server(completed, self.concurrent)
        # Destroy the round's batch and attribute its timing to this round.
        self._destroy(completed, self.concurrent)
        client = [elapsed for elapsed, _, _ in results]
        server = [srv for _, srv, _ in results if srv is not None]
        return client, server, errors

    def _run_concurrent(self, on_progress) -> None:
        self.phase = "concurrent"
        self.phase_done = 0
        self.phase_total = self.concurrent_rounds
        started = time.perf_counter()
        for _ in range(self.concurrent_rounds):
            if self.cancelled:
                break
            samples, server_samples, errors = self._run_concurrent_round(
                self.concurrent_workers
            )
            with self._lock:
                self.concurrent.samples_ms.extend(samples)
                self.concurrent.server_samples_ms.extend(server_samples)
                self.concurrent.errors += errors
            self.phase_done += 1
            self._progress(on_progress, samples[0] if samples else None)
        self.concurrent.wall_ms = (time.perf_counter() - started) * 1000

    # Entry
    def run(
        self, on_progress=None, *, only: str | None = None
    ) -> dict[str, LatencyScenario]:
        """Run the scenarios; ``only`` can run just ``serial`` or ``concurrent``."""

        try:
            if not self.template_id:
                raise CliError("templateID is empty")
            if only in (None, "serial"):
                self._run_serial(on_progress)
            if only in (None, "concurrent") and not self.cancelled:
                self._run_concurrent(on_progress)
        except (CliError, OSError) as exc:
            self.error = str(exc)
        finally:
            self.phase = "cancelled" if self.cancelled else "done"
            self.phase_done = self.phase_total
            self._progress(on_progress)
        return {"serial": self.serial, "concurrent": self.concurrent}

    def spec_stats(self) -> dict[str, float]:
        """Return the benchmark template spec for the UI."""

        stats: dict[str, float] = {}
        if self.cpu:
            stats["bench_cpu"] = float(self.cpu)
        if self.mem:
            stats["bench_mem"] = float(self.mem)
        return stats
