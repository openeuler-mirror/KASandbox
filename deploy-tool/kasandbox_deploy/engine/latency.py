"""E2B sandbox creation latency benchmark (serial and concurrent)."""

from __future__ import annotations

import importlib.util
import os
import re
import threading
import time
from datetime import datetime
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field

from ..core import http
from ..core.errors import CliError
from ..core.paths import E2B_API_PORT
from .bench_jobs import BenchJob, SandboxBackend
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
#: Upper bound on parallel sandbox deletions during cleanup.
DELETE_WORKERS = 16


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

    payload = http.get_json(
        f"{_base_url()}/templates",
        headers={"X-API-Key": team_api_key()},
        timeout=REQUEST_TIMEOUT,
    )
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
    #: Sandbox ids whose deletion failed; kept so the caller can report/retry them.
    failed_ids: list[str] = field(default_factory=list)

    def stats(self) -> dict[str, float | None]:
        return latency_stats(self.samples_ms)

    def server_stats(self) -> dict[str, float | None]:
        return latency_stats(self.server_samples_ms)

    def destroy_stats(self) -> dict[str, float | None]:
        return latency_stats(self.destroy_ms)


@dataclass(frozen=True)
class LatencyConfig:
    """All configuration for one latency benchmark run."""

    template_id: str = ""
    serial_rounds: int = SERIAL_ROUNDS
    concurrent_workers: int = CONCURRENT_WORKERS
    concurrent_rounds: int = CONCURRENT_ROUNDS
    timeout: int = 3600
    use_sdk: bool | None = None
    cpu: float | None = None
    mem: float | None = None
    spec_note: str = ""


class _LatencyBackend:
    """``SandboxBackend`` adapter for the e2b SDK or the local HTTP API."""

    def __init__(self, job: "LatencyJob") -> None:
        self._job = job

    def create(self, template_id: str, *, timeout: int) -> str:
        job = self._job
        if job.use_sdk:
            try:
                sandbox = job._sdk_create()
            except CliError:
                raise
            except Exception as exc:  # noqa: BLE001 - SDK exception types vary
                raise CliError(f"Sandbox.create failed: {exc}") from exc
            sandbox_id = str(getattr(sandbox, "sandbox_id", "") or "")
            if not sandbox_id:
                raise CliError("Sandbox.create returned no sandbox_id")
            job._handles[sandbox_id] = sandbox
            return sandbox_id
        body = http.request_json(
            "POST",
            f"{_base_url()}/sandboxes",
            headers={"X-API-Key": job._load_key(), "Content-Type": "application/json"},
            json_body={"templateID": template_id, "timeout": timeout},
            timeout=REQUEST_TIMEOUT,
            expected=tuple(range(200, 300)),
        )
        if not isinstance(body, dict):
            raise CliError("create returned an invalid response")
        sandbox_id = str(body.get("sandboxID") or body.get("sandboxId") or "")
        if not sandbox_id:
            raise CliError(str(body.get("message") or "create returned no sandboxID"))
        return sandbox_id

    def delete(self, sandbox_id: str) -> bool:
        job = self._job
        sandbox = job._handles.pop(sandbox_id, None)
        if sandbox is not None:
            try:
                sandbox.kill()
                return True
            except Exception:  # noqa: BLE001 - fall back to the HTTP API
                pass
        try:
            status, _body = http.request(
                "DELETE",
                f"{_base_url()}/sandboxes/{sandbox_id}",
                headers={"X-API-Key": job._load_key()},
                timeout=REQUEST_TIMEOUT,
            )
            return 200 <= status < 300
        except (CliError, OSError):
            return False

    def list(self) -> list[str]:
        job = self._job
        try:
            payload = http.get_json(
                f"{_base_url()}/sandboxes",
                headers={"X-API-Key": job._load_key()},
                timeout=REQUEST_TIMEOUT,
            )
        except (CliError, OSError, ValueError):
            return []
        if isinstance(payload, dict):
            payload = payload.get("sandboxes") or payload.get("items") or []
        ids: list[str] = []
        for item in payload if isinstance(payload, list) else []:
            if not isinstance(item, dict):
                continue
            sandbox_id = str(
                item.get("sandboxID") or item.get("sandboxId") or item.get("id") or ""
            )
            if sandbox_id:
                ids.append(sandbox_id)
        return ids


class LatencyJob(BenchJob):
    """Run serial and concurrent latency tests in the background."""

    def __init__(
        self,
        template_id: str | LatencyConfig = "",
        **legacy: object,
    ) -> None:
        if isinstance(template_id, LatencyConfig):
            if legacy:
                raise TypeError(
                    "LatencyJob(config) does not accept extra keyword arguments: "
                    + ", ".join(sorted(legacy))
                )
            config = template_id
        else:
            try:
                config = LatencyConfig(template_id=str(template_id), **legacy)  # type: ignore[arg-type]
            except TypeError as exc:
                raise TypeError(f"LatencyJob: {exc}") from exc
        super().__init__(initial_phase="serial")
        self.config = config
        self.template_id = config.template_id
        #: Use the SDK when available; otherwise fall back to HTTP.
        self.use_sdk = (
            sdk_available()
            if config.use_sdk is None
            else bool(config.use_sdk) and sdk_available()
        )
        self.cpu = config.cpu
        self.mem = config.mem
        self.spec_note = config.spec_note
        self._handles: dict[str, object] = {}
        #: Request send time per sample, used to read back startedAt.
        self._request_walls: dict[str, float] = {}
        self._sdk_ready = False
        self._api_key: str | None = None
        #: First sample exception; promoted to ``self.error`` only when every sample failed.
        self._first_error = ""
        self.serial_rounds = max(1, config.serial_rounds)
        self.concurrent_workers = max(1, config.concurrent_workers)
        self.concurrent_rounds = max(1, config.concurrent_rounds)
        self.timeout = config.timeout
        self.serial = LatencyScenario("SERIAL")
        self.concurrent = LatencyScenario("CONCURRENT")
        self.phase_total = self.serial_rounds
        #: Sandbox ids whose deletion failed during this run.
        self.failed_delete_ids: list[str] = []
        self.backend: SandboxBackend = _LatencyBackend(self)

    # Preparation
    def _load_key(self) -> str:
        """Read the team API key once (before any sample is timed)."""

        if self._api_key is None:
            self._api_key = team_api_key()
        return self._api_key

    def _load_sdk(self) -> None:
        """Import the optional e2b SDK and seed its environment before timing."""

        key = self._load_key()
        if self._sdk_ready:
            return
        os.environ.setdefault("E2B_API_URL", _base_url())
        os.environ.setdefault("E2B_HTTP_SSL", "false")
        os.environ.setdefault("E2B_DOMAIN", "e2b.app")
        os.environ.setdefault("E2B_API_KEY", key)
        try:
            from e2b import Sandbox  # noqa: PLC0415 - optional dependency
        except Exception as exc:  # noqa: BLE001 - import errors vary by install
            raise CliError(f"无法导入 e2b SDK: {exc}") from exc
        self._Sandbox = Sandbox
        self._sdk_ready = True

    def _prepare(self) -> None:
        """Finish slow one-time work (key read, SDK import) outside the measure window."""

        self._load_key()
        if self.use_sdk:
            self._load_sdk()

    # SDK
    def _sdk_create(self) -> object:
        """Create a sandbox with the e2b SDK."""

        self._load_sdk()
        return self._Sandbox.create(self.template_id, timeout=self.timeout)

    # HTTP
    def _create_once(self) -> tuple[float, float | None, str]:
        """Create one sandbox; return (client ms, server ms, sandbox_id)."""

        request_wall = time.time()
        started = time.perf_counter()
        sandbox_id = self.backend.create(self.template_id, timeout=self.timeout)
        elapsed_ms = (time.perf_counter() - started) * 1000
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

        try:
            detail = http.get_json(
                f"{_base_url()}/sandboxes/{sandbox_id}",
                headers={"X-API-Key": self._load_key()},
                timeout=REQUEST_TIMEOUT,
            )
        except (CliError, OSError, ValueError):
            return None
        if not isinstance(detail, dict):
            return None
        started_at = _parse_epoch(str(detail.get("startedAt") or ""))
        if started_at is None:
            return None
        server_ms = (started_at - request_wall) * 1000
        return server_ms if server_ms >= 0 else None

    def _destroy(self, ids: list[str], scenario: LatencyScenario) -> None:
        """Destroy a batch with bounded concurrency; record timings and failed ids.

        Runs in the ``finally`` block of every creation phase so a crash or a
        cancellation cannot leave the sandboxes behind for a full hour.
        """

        if not ids:
            return

        def delete_one(sandbox_id: str) -> tuple[str, bool]:
            started = time.perf_counter()
            try:
                ok = bool(self._kill_one(sandbox_id))
            except Exception:  # noqa: BLE001 - one failed delete must not stop the batch
                ok = False
            if ok:
                elapsed = (time.perf_counter() - started) * 1000
                with self._lock:
                    scenario.destroy_ms.append(elapsed)
            return sandbox_id, ok

        with ThreadPoolExecutor(max_workers=min(DELETE_WORKERS, len(ids))) as pool:
            outcomes = list(pool.map(delete_one, ids))
        failed = [sandbox_id for sandbox_id, ok in outcomes if not ok]
        if failed:
            self._remember_failed(scenario, failed)

    def _remember_failed(
        self, scenario: LatencyScenario | None, ids: list[str]
    ) -> None:
        """Keep ids whose deletion failed so they can be reported and retried."""

        if not ids:
            return
        with self._lock:
            for sandbox_id in ids:
                if sandbox_id not in self.failed_delete_ids:
                    self.failed_delete_ids.append(sandbox_id)
                if scenario is not None and sandbox_id not in scenario.failed_ids:
                    scenario.failed_ids.append(sandbox_id)

    def _note_error(self, error: BaseException | str) -> None:
        """Remember the first sample failure (thread-safe); promoted when all fail."""

        message = str(error) or type(error).__name__
        with self._lock:
            if not self._first_error:
                self._first_error = message

    def _kill_one(self, sandbox_id: str) -> bool:
        return bool(self.backend.delete(sandbox_id))

    def _delete_ids(self, ids: list[str]) -> list[str]:
        """Best-effort concurrent delete without timing; return ids still alive."""

        if not ids:
            return []

        def delete_one(sandbox_id: str) -> tuple[str, bool]:
            try:
                return sandbox_id, bool(self._kill_one(sandbox_id))
            except Exception:  # noqa: BLE001 - cleanup must not abort the batch
                return sandbox_id, False

        with ThreadPoolExecutor(max_workers=min(DELETE_WORKERS, len(ids))) as pool:
            outcomes = list(pool.map(delete_one, ids))
        return [sandbox_id for sandbox_id, ok in outcomes if not ok]

    def scenario(self, name: str) -> LatencyScenario:
        """Return the scenario for a test item name."""

        return {
            "serial": self.serial,
            "concurrent": self.concurrent,
        }.get(name, LatencyScenario(name))

    # Scenarios
    def _run_serial(self) -> None:
        self.phase = "serial"
        self.phase_done = 0
        self.phase_total = self.serial_rounds
        started = time.perf_counter()
        created: list[str] = []
        try:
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
                except (CliError, OSError, ValueError) as exc:
                    self._note_error(exc)
                    with self._lock:
                        self.serial.errors += 1
                self.phase_done += 1
                self._notify(sample)
            self._collect_server(created, self.serial)
        finally:
            # Destroy after creation, matching the reference create-kill metric.
            # The finally block also covers cancellation and unexpected errors.
            self.phase = "destroy"
            self._notify()
            self._destroy(created, self.serial)
            self.serial.wall_ms = (time.perf_counter() - started) * 1000

    def _run_concurrent_round(
        self, workers: int
    ) -> tuple[list[float], list[float], int]:
        """Run one concurrent round; return (client, server, errors)."""

        barrier = threading.Barrier(workers)
        results: list[tuple[float, float | None, str]] = []
        errors = 0
        round_lock = threading.Lock()

        def task() -> None:
            nonlocal errors
            try:
                barrier.wait(timeout=30)
            except threading.BrokenBarrierError:
                with round_lock:
                    errors += 1
                self._note_error("barrier timeout")
                return
            try:
                outcome = self._create_once()
            except (CliError, OSError, ValueError) as exc:
                with round_lock:
                    errors += 1
                self._note_error(exc)
                return
            with round_lock:
                results.append(outcome)

        try:
            with ThreadPoolExecutor(max_workers=workers) as pool:
                list(pool.map(lambda _: task(), range(workers)))
            completed = [sandbox_id for _, _, sandbox_id in results]
            self._collect_server(completed, self.concurrent)
            client = [elapsed for elapsed, _, _ in results]
            server = [srv for _, srv, _ in results if srv is not None]
            return client, server, errors
        finally:
            # Destroy the round's batch even when collection raised or was cancelled.
            completed = [sandbox_id for _, _, sandbox_id in results]
            self._destroy(completed, self.concurrent)

    def _run_concurrent(self) -> None:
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
            self._notify(samples[0] if samples else None)
        self.concurrent.wall_ms = (time.perf_counter() - started) * 1000

    # Entry
    def run(
        self, on_progress=None, *, only: str | None = None
    ) -> dict[str, LatencyScenario]:
        """Run the scenarios; ``only`` can run just ``serial`` or ``concurrent``."""

        self._progress_cb = on_progress
        try:
            if not self.template_id:
                raise CliError("templateID is empty")
            # Read the key and import the optional SDK before any timing starts.
            self._prepare()
            if only in (None, "serial"):
                self._run_serial()
            if only in (None, "concurrent") and not self.cancelled:
                self._run_concurrent()
        except (CliError, OSError, ValueError, ImportError) as exc:
            self.error = str(exc)
        finally:
            # Last-resort cleanup for SDK handles that escaped a failed create path.
            leftovers = list(self._handles)
            if leftovers:
                remaining = self._delete_ids(leftovers)
                if remaining is None:  # stubs may not return the failed list
                    remaining = leftovers
                self._remember_failed(None, list(remaining))
            # All create samples failing must surface the first real exception.
            if (
                not self.error
                and not self.serial.samples_ms
                and not self.concurrent.samples_ms
                and self._first_error
            ):
                self.error = self._first_error
            self._finish()
        return {"serial": self.serial, "concurrent": self.concurrent}

    def spec_stats(self) -> dict[str, float]:
        """Return the benchmark template spec for the UI."""

        stats: dict[str, float] = {}
        if self.cpu:
            stats["bench_cpu"] = float(self.cpu)
        if self.mem:
            stats["bench_mem"] = float(self.mem)
        return stats
