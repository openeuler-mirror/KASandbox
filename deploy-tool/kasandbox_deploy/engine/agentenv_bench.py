"""AgentENV sandbox benchmark: HTTP API vs the ``aenv`` CLI."""

from __future__ import annotations

import json
import os
import shutil
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from pathlib import Path

from ..core import http
from ..core.errors import CliError
from ..core.exec import run, run_json
from ..core.paths import AGENTENV_HTTP_PORT
from .benchmark import _aenv_sandbox_id
from .bench_jobs import BenchJob, SandboxBackend
from .latency import latency_stats

#: Concurrency cap matching the reference script; higher only measures queueing.
MAX_CONCURRENCY = 20
#: Default concurrency levels: 1 (serial baseline), 4, and 8.
DEFAULT_CONCURRENCIES = (1, 4, 8)
#: Sampling rounds; the second round swaps path order.
ROUNDS = 2
#: Minimum samples per level, round, and path.
MIN_BATCH = 10
REQUEST_TIMEOUT = 180.0
CLI_TIMEOUT = 300.0
#: Max wait at the wave barrier so one stuck thread cannot block the wave.
BARRIER_TIMEOUT = 30.0
#: Sandbox auto-reclaim timeout; long enough not to reclaim mid-measurement.
SANDBOX_TIMEOUT = 3600
#: API key locations written by the AgentENV service.
API_KEY_FILES = (
    Path("/var/lib/aenv/secrets/api-key"),
    Path("/var/lib/aenv/api-key"),
)
#: Marker for warm-up samples in details.
WARMUP_INDEX = -1

PATH_LABELS = {"http": "HTTP", "cli": "CLI"}


def api_key() -> str:
    """Return the AgentENV API key from the environment or install directory."""

    from_env = os.environ.get("AGENTENV_API_KEY", "").strip()
    if from_env:
        return from_env
    for path in API_KEY_FILES:
        try:
            text = path.read_text(encoding="utf-8").strip()
        except OSError:
            continue
        if text:
            return text
    return ""


def http_available() -> bool:
    return bool(api_key())


def cli_available() -> bool:
    return shutil.which("aenv") is not None


@dataclass
class Sample:
    """One sample matching the reference script's JSON fields."""

    path: str
    concurrency: int
    index: int
    #: ``None`` for a failed create (or barrier timeout): no latency was measured.
    create_ms: float | None
    delete_ms: float | None = None
    error: str = ""


@dataclass
class PathResult:
    """Samples and per-level statistics for one path."""

    path: str
    create_ms: list[float] = field(default_factory=list)
    delete_ms: list[float] = field(default_factory=list)
    create_by_level: dict[int, list[float]] = field(default_factory=dict)
    delete_by_level: dict[int, list[float]] = field(default_factory=dict)
    errors: int = 0
    wall_ms: float = 0.0

    def stats(self) -> dict[str, float | None]:
        return latency_stats(self.create_ms)

    def delete_stats(self) -> dict[str, float | None]:
        return latency_stats(self.delete_ms)

    def levels(self) -> list[int]:
        """Return concurrency levels seen, ascending."""

        return sorted(self.create_by_level)

    def level_stats(self, level: int, *, delete: bool = False) -> dict[str, float | None]:
        """Return statistics for one level (create or delete)."""

        source = self.delete_by_level if delete else self.create_by_level
        return latency_stats(source.get(level, []))


#: AgentENV runtime config; p2p_enabled must be off on a single node.
AENV_CONFIG = Path("/var/lib/aenv/config/config.toml")


def ensure_local_snapshot_backend() -> str:
    """Disable snapshot P2P when this single node has no P2P cluster."""

    config = AENV_CONFIG
    if not config.is_file():
        return ""
    text = config.read_text(encoding="utf-8")
    if "p2p_enabled = true" not in text:
        return ""
    if any(
        line.strip().startswith("scheduler_endpoint") and "=" in line
        for line in text.splitlines()
    ):
        return ""
    backup = config.with_name(config.name + ".bak-p2p")
    if not backup.exists():
        backup.write_text(text, encoding="utf-8")
    config.write_text(
        text.replace("p2p_enabled = true", "p2p_enabled = false"), encoding="utf-8"
    )
    run(["systemctl", "restart", "aenv"], timeout=180)
    return "已禁用快照 P2P（单机无 P2P 集群）"


class _AgentEnvBackend:
    """``SandboxBackend`` over one AgentENV transport path (http or cli)."""

    def __init__(self, job: "AgentEnvBenchJob", path: str) -> None:
        self._job = job
        self.path = path

    def create(self, template_id: str, *, timeout: int) -> str:
        return self._job._create(self.path)

    def delete(self, sandbox_id: str) -> bool:
        try:
            self._job._delete(self.path, sandbox_id)
            return True
        except (CliError, OSError, ValueError):
            return False

    def list(self) -> list[str]:
        if self.path == "http":
            try:
                payload = http.get_json(
                    f"http://127.0.0.1:{AGENTENV_HTTP_PORT}/sandboxes",
                    headers={"X-API-Key": api_key()},
                    timeout=REQUEST_TIMEOUT,
                )
            except (CliError, OSError, ValueError):
                return []
            if isinstance(payload, dict):
                payload = payload.get("sandboxes") or payload.get("items") or []
        else:
            try:
                payload = run_json(
                    ["aenv", "list", "--output", "json"],
                    timeout=CLI_TIMEOUT,
                    check=True,
                )
            except (CliError, OSError, ValueError):
                return []
            if isinstance(payload, dict):
                payload = payload.get("sandboxes") or payload.get("items") or []
        ids: list[str] = []
        for item in payload if isinstance(payload, list) else []:
            if isinstance(item, str):
                ids.append(item)
            elif isinstance(item, dict):
                sandbox_id = str(
                    item.get("sandboxID")
                    or item.get("sandboxId")
                    or item.get("id")
                    or item.get("name")
                    or ""
                )
                if sandbox_id:
                    ids.append(sandbox_id)
        return ids


class AgentEnvBenchJob(BenchJob):
    """Run HTTP and CLI latency tests in the background."""

    def __init__(
        self,
        template_id: str,
        *,
        concurrencies: tuple[int, ...] = DEFAULT_CONCURRENCIES,
        rounds: int = ROUNDS,
        timeout: int = SANDBOX_TIMEOUT,
    ) -> None:
        super().__init__(initial_phase="warmup")
        self.template_id = template_id
        concurrencies = tuple(int(item) for item in concurrencies) or DEFAULT_CONCURRENCIES
        for value in concurrencies:
            if not 1 <= value <= MAX_CONCURRENCY:
                raise CliError(
                    f"并发 {value} 超出范围（1–{MAX_CONCURRENCY}）；"
                    "再高的并发测到的只是排队"
                )
        self.concurrencies = concurrencies
        self.rounds = max(1, int(rounds))
        self.timeout = timeout
        self.paths = tuple(
            path
            for path, usable in (("http", http_available()), ("cli", cli_available()))
            if usable
        )
        if not self.paths:
            raise CliError(
                "AgentENV 压测需要 HTTP API Key（/var/lib/aenv/secrets/api-key，"
                "或设置 AGENTENV_API_KEY）或 aenv CLI 之一"
            )
        self.note = ensure_local_snapshot_backend()
        self.scenarios = {path: PathResult(path) for path in self.paths}
        self.samples: list[Sample] = []
        self.backends: dict[str, SandboxBackend] = {
            path: _AgentEnvBackend(self, path) for path in self.paths
        }

    def scenario(self, name: str) -> PathResult:
        """Return the result for a test item name."""

        return self.scenarios.get(name) or PathResult(name)

    # Transports
    def _http(self, method: str, path: str, body: dict | None = None) -> dict:
        status, raw = http.request(
            method,
            f"http://127.0.0.1:{AGENTENV_HTTP_PORT}{path}",
            headers={"X-API-Key": api_key(), "Content-Type": "application/json"},
            json_body=body,
            timeout=REQUEST_TIMEOUT,
        )
        if status not in (200, 201, 204):
            raise CliError(f"{method} {path}: HTTP {status} {(raw or '')[:120]!r}")
        if not raw:
            return {}
        try:
            payload = json.loads(raw)
        except json.JSONDecodeError:
            return {}
        return payload if isinstance(payload, dict) else {}

    #: Snapshot-backend errors worth retrying after an aenv restart.
    TRANSIENT_CREATE = (
        "Failed to load snapshot with file backend",
        "Connection refused",
        "ublk-daemon.sock",
    )
    #: Errors that require restarting aenv before retrying; the socket is not recreated otherwise.
    RESTART_ON = ("ublk-daemon.sock", "Failed to load snapshot with file backend")
    CREATE_ATTEMPTS = 3
    CREATE_RETRY_SECONDS = 5.0

    def _create_with_retry(self, path: str) -> str:
        """Warm-up only: retry transient snapshot errors, restarting aenv if needed.

        The waits and ``systemctl restart aenv`` calls are deliberately kept
        out of the measured phases; measured samples call ``_create`` once.
        """

        last = ""
        for attempt in range(self.CREATE_ATTEMPTS):
            try:
                return self._create(path)
            except (CliError, OSError) as exc:
                message = str(exc)
                if not any(hint in message for hint in self.TRANSIENT_CREATE):
                    raise
                last = message
                if attempt + 1 < self.CREATE_ATTEMPTS and not self._stop():
                    if any(hint in message for hint in self.RESTART_ON):
                        # Restart aenv to recreate a deleted ublk socket, then wait before retrying.
                        run(["systemctl", "restart", "aenv"], timeout=180)
                    time.sleep(self.CREATE_RETRY_SECONDS)
        raise CliError(last or "create failed")

    def _create(self, path: str) -> str:
        if path == "http":
            payload = self._http(
                "POST",
                "/sandboxes",
                {"templateID": self.template_id, "timeout": self.timeout},
            )
            sandbox_id = str(payload.get("sandboxID") or payload.get("sandboxId") or "")
            if not sandbox_id:
                raise CliError(str(payload.get("message") or "create returned no sandboxID"))
            return sandbox_id
        result = run(
            ["aenv", "start", self.template_id, "-d", "--timeout", str(self.timeout)],
            timeout=CLI_TIMEOUT,
        )
        sandbox_id = _aenv_sandbox_id(result.stdout or "")
        if result.returncode != 0 or not sandbox_id:
            detail = ((result.stdout or "") + (result.stderr or "")).strip()
            raise CliError(detail[-160:] or "aenv start failed")
        return sandbox_id

    def _delete(self, path: str, sandbox_id: str) -> None:
        if path == "http":
            self._http("DELETE", f"/sandboxes/{sandbox_id}")
            return
        result = run(["aenv", "delete", sandbox_id], timeout=CLI_TIMEOUT)
        if result.returncode != 0:
            detail = ((result.stdout or "") + (result.stderr or "")).strip()
            raise CliError(detail[-160:] or "aenv delete failed")

    # Sampling
    def _record(
        self,
        path: str,
        create_ms: float | None,
        delete_ms: float | None,
        error: str,
        *,
        concurrency: int,
        index: int,
        warmup: bool,
    ) -> None:
        with self._lock:
            if not warmup:
                result = self.scenarios[path]
                # Failed creates have no create latency to report; a failed
                # delete still leaves a valid create sample behind.
                if create_ms is not None:
                    result.create_ms.append(create_ms)
                    result.create_by_level.setdefault(concurrency, []).append(create_ms)
                if delete_ms is not None and not error:
                    result.delete_ms.append(delete_ms)
                    result.delete_by_level.setdefault(concurrency, []).append(delete_ms)
                if error:
                    result.errors += 1
                self.samples.append(
                    Sample(path, concurrency, index, create_ms, delete_ms, error)
                )
                self.phase_done += 1
            if error and not self._abort:
                # Stop scaling on the first failure, but keep samples already collected.
                self._abort = True
                self.error = error
        self._notify(create_ms)

    def _one(
        self,
        path: str,
        *,
        concurrency: int,
        index: int,
        warmup: bool = False,
    ) -> float | None:
        """Create a sandbox and delete it, returning create latency in ms."""

        if self._stop():
            return None
        started = time.perf_counter()
        try:
            if warmup:
                # Retries/restarts are recovery actions for the single-threaded
                # warm-up phase only.
                sandbox_id = self._create_with_retry(path)
            else:
                # A measured sample is attempted exactly once so retry sleeps
                # and concurrent restarts cannot pollute create latency.
                sandbox_id = self._create(path)
        except (CliError, OSError, ValueError) as exc:
            self._record(
                path,
                None,
                None,
                f"{'warmup ' if warmup else ''}create: {exc}",
                concurrency=concurrency,
                index=index,
                warmup=warmup,
            )
            return None
        create_ms = (time.perf_counter() - started) * 1000
        started = time.perf_counter()
        error = ""
        delete_ms: float | None = None
        try:
            self._delete(path, sandbox_id)
            delete_ms = (time.perf_counter() - started) * 1000
        except (CliError, OSError, ValueError) as exc:
            error = f"{'warmup ' if warmup else ''}delete: {exc}"
        self._record(
            path,
            create_ms,
            delete_ms,
            error,
            concurrency=concurrency,
            index=index,
            warmup=warmup,
        )
        return create_ms

    def _wave(self, path: str, size: int, start_index: int, concurrency: int) -> None:
        """Run a barrier wave; ``concurrency`` is the configured level, not ``size``."""

        barrier = threading.Barrier(size)

        def task(offset: int) -> None:
            try:
                barrier.wait(timeout=BARRIER_TIMEOUT)
            except threading.BrokenBarrierError:
                self._record(
                    path,
                    None,
                    None,
                    "barrier timeout",
                    concurrency=concurrency,
                    index=offset,
                    warmup=False,
                )
                return
            self._one(path, concurrency=concurrency, index=offset)

        with ThreadPoolExecutor(max_workers=size) as pool:
            list(pool.map(task, range(start_index, start_index + size)))

    def _run_round(self, path: str, concurrency: int) -> None:
        batch = max(MIN_BATCH, concurrency)
        for begin in range(0, batch, concurrency):
            if self._stop():
                return
            self._wave(path, min(concurrency, batch - begin), begin, concurrency)

    # Scenarios
    def _planned_samples(self, paths: tuple[str, ...]) -> int:
        warmup = len(paths) * len(self.concurrencies)
        measured = sum(
            max(MIN_BATCH, concurrency) * len(paths) * self.rounds
            for concurrency in self.concurrencies
        )
        return warmup + measured

    def run(self, on_progress=None, *, only: str | None = None) -> dict[str, PathResult]:
        """Run the paths selected by ``only`` (``http`` / ``cli``), or both."""

        self._progress_cb = on_progress
        started = time.perf_counter()
        try:
            if not self.template_id:
                raise CliError("templateID is empty")
            paths = tuple(path for path in self.paths if only is None or path == only)
            if not paths:
                raise CliError(f"未知的压测链路: {only}")
            self.phase = "warmup"
            self.phase_done = 0
            self.phase_total = self._planned_samples(paths)
            self._notify()
            # Warm up both paths alternately; any failure stops scaling.
            for concurrency in self.concurrencies:
                for path in paths:
                    if self._stop():
                        break
                    self._one(path, concurrency=concurrency, index=WARMUP_INDEX, warmup=True)
            if not self._stop():
                self.phase = "running"
                self._notify()
                for round_index in range(self.rounds):
                    # Reverse path order in the second round to offset first-runner bias.
                    order = paths if round_index % 2 == 0 else tuple(reversed(paths))
                    for concurrency in self.concurrencies:
                        for path in order:
                            if self._stop():
                                break
                            self._run_round(path, concurrency)
                            self._notify()
        except (CliError, OSError) as exc:
            self.error = str(exc)
        finally:
            wall_ms = (time.perf_counter() - started) * 1000
            with self._lock:
                for result in self.scenarios.values():
                    result.wall_ms = wall_ms
            self._finish()
        return self.scenarios

    # Reporting
    def rows(self) -> list[dict]:
        """Return per-sample details for external comparison."""

        with self._lock:
            samples = list(self.samples)
        return [
            {
                "path": PATH_LABELS.get(sample.path, sample.path),
                "concurrency": sample.concurrency,
                "index": sample.index,
                "create_ms": round(sample.create_ms, 1)
                if sample.create_ms is not None
                else None,
                "delete_ms": round(sample.delete_ms, 1)
                if sample.delete_ms is not None
                else None,
                "error": sample.error,
            }
            for sample in samples
        ]
