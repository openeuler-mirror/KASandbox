"""Cube sandbox create benchmark: CRI and native measured separately."""

from __future__ import annotations

import json
import os
import pathlib
import re
import shutil
import subprocess
import tempfile
import time
from collections.abc import Iterator
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager, nullcontext
from dataclasses import dataclass, field

from ..core import http
from ..core.errors import CliError
from ..core.exec import run
from ..core.paths import CUBE_API_PORT
from .benchmark import backend_sandbox_ids, destroy_sandboxes
from .bench_jobs import BenchJob, SandboxBackend
from .latency import latency_stats

#: Small tiers as (concurrency, total), matching the reference defaults.
SMALL_PAIRS = ((1, 20), (10, 20), (20, 20))
#: Primary evidence tier and round count.
C50_PAIR = (50, 50)
C50_ROUNDS = 8
REQUEST_TIMEOUT = 180.0
CRI_TIMEOUT = 900.0
#: Default cube-e2e locations; PATH and env vars can override.
CUBE_E2E_CANDIDATES = (
    "/home/cube/cri/bin/cube-e2e",
    "/usr/local/bin/cube-e2e",
)
#: Probe order for existing sockets: system unit, then temp path.
CRI_SOCKET_CANDIDATES = (
    "/run/cri-multiplex.sock",
    "/tmp/cube-verify/cri.sock",
)
#: Default cri-multiplex binaries for a self-started mux.
MUX_BIN_CANDIDATES = (
    "/opt/e2b-infra/bin/cri-multiplex",
    "/usr/local/bin/cri-multiplex",
)
CUBELET_ADDRESS = os.environ.get("CUBE_CUBELET_ADDRESS", "127.0.0.1:9999")
#: Readiness wait when starting a mux ourselves (seconds).
MUX_START_TIMEOUT = 15.0

PATHS = ("cri", "native")

_CRI_METRIC = re.compile(
    r"\[CRIMetric\] op=create c=(\d+) n=(\d+) ok=(\d+) fail=(\d+) "
    r"wall_ms=([\d.]+) avg_ms=([\d.]+) min_ms=[\d.]+ "
    r"p50_ms=([\d.]+) p95_ms=([\d.]+) max_ms=([\d.]+)"
)


def percentile_nearest(values: list[float], pct: float) -> float:
    """Return the nearest-rank percentile (``sorted[int((n-1) * pct)]``)."""

    if not values:
        return 0.0
    ordered = sorted(values)
    if len(ordered) == 1:
        return ordered[0]
    return ordered[int((len(ordered) - 1) * pct)]


def cube_e2e_bin() -> str:
    """Return the cube-e2e path from env, PATH, or default locations."""

    from_env = os.environ.get("CUBE_E2E_BIN", "").strip()
    if from_env and os.access(from_env, os.X_OK):
        return from_env
    found = shutil.which("cube-e2e")
    if found:
        return found
    for candidate in CUBE_E2E_CANDIDATES:
        if os.access(candidate, os.X_OK):
            return candidate
    return ""


def mux_bin() -> str:
    """Return an available cri-multiplex binary."""

    from_env = os.environ.get("CUBE_MUX_BIN", "").strip()
    if from_env and os.access(from_env, os.X_OK):
        return from_env
    for candidate in MUX_BIN_CANDIDATES:
        if os.access(candidate, os.X_OK):
            return candidate
    return shutil.which("cri-multiplex") or ""


def socket_path(value: str) -> str:
    return value.removeprefix("unix://")


def _listener_pid(socket: str) -> int:
    """Return the PID listening on a unix socket, or 0."""

    result = run(["ss", "-xlp"], timeout=10)
    if result.returncode != 0:
        return 0
    for line in (result.stdout or "").splitlines():
        if f"{socket} " in line and "pid=" in line:
            match = re.search(r"pid=(\d+)", line)
            if match:
                return int(match.group(1))
    return 0


def is_cube_enabled(socket: str) -> bool:
    """Return whether the mux behind ``socket`` has ``-cube-enabled=true``."""

    pid = _listener_pid(socket)
    if not pid:
        return False
    try:
        raw = pathlib.Path(f"/proc/{pid}/cmdline").read_bytes()
    except OSError:
        return False
    return b"-cube-enabled=true" in raw.replace(b"\x00", b" ")


def cri_available() -> bool:
    """Return whether cube-e2e and a cube-enabled mux are available."""

    if not cube_e2e_bin():
        return False
    if os.environ.get("CUBE_CRI_SOCKET", "").strip():
        return True
    if any(
        os.path.exists(candidate) and is_cube_enabled(candidate)
        for candidate in CRI_SOCKET_CANDIDATES
    ):
        return True
    return bool(mux_bin())


@dataclass
class MuxHandle:
    """cri-multiplex endpoint; ``started`` means we must clean it up."""

    cri_socket: str
    admin_socket: str
    started: bool = False
    proc: object | None = None
    workdir: pathlib.Path | None = None
    note: str = ""

    @property
    def cri_endpoint(self) -> str:
        return f"unix://{self.cri_socket}"

    @property
    def admin_endpoint(self) -> str:
        return f"unix://{self.admin_socket}"

    def stop(self) -> None:
        if not self.started:
            return
        proc = self.proc
        try:
            if proc is not None:
                try:
                    proc.terminate()
                    proc.wait(timeout=10)
                except (OSError, subprocess.TimeoutExpired, TimeoutError, ValueError):
                    # ``subprocess.TimeoutExpired`` is not an OSError; catch it
                    # explicitly so kill() and the workdir cleanup still run.
                    try:
                        proc.kill()
                    except (OSError, ValueError):
                        pass
                    try:
                        proc.wait(timeout=5)
                    except (OSError, subprocess.TimeoutExpired, ValueError):
                        pass
        finally:
            if self.workdir is not None:
                shutil.rmtree(self.workdir, ignore_errors=True)


@contextmanager
def resolve_mux() -> Iterator[MuxHandle]:
    """Return a cube-enabled multiplexer, starting one if needed."""

    explicit = os.environ.get("CUBE_CRI_SOCKET", "").strip()
    if explicit:
        admin = os.environ.get("CUBE_ADMIN_SOCKET", "").strip()
        handle = MuxHandle(
            socket_path(explicit),
            socket_path(admin) if admin else socket_path(explicit).replace("cri.sock", "admin.sock"),
            note="use CUBE_CRI_SOCKET as given",
        )
        yield handle
        return

    for candidate in CRI_SOCKET_CANDIDATES:
        if os.path.exists(candidate) and is_cube_enabled(candidate):
            yield MuxHandle(
                candidate,
                candidate.replace("cri.sock", "admin.sock"),
                note=f"reuse cube-enabled mux at {candidate}",
            )
            return

    binary = mux_bin()
    if not binary:
        raise CliError(
            "没有可用的 cube-enabled multiplexer：现成 socket 都不带 "
            "-cube-enabled，且找不到 cri-multiplex 二进制；"
            "可用 CUBE_CRI_SOCKET 指定，或 CUBE_MUX_BIN 指定二进制"
        )
    workdir = pathlib.Path(tempfile.mkdtemp(prefix="cube-bench-mux-"))
    cri_socket = str(workdir / "cri.sock")
    admin_socket = str(workdir / "admin.sock")
    handle = MuxHandle(cri_socket, admin_socket, started=True, workdir=workdir)
    try:
        proc = subprocess.Popen(
            [
                binary,
                "-cube-enabled=true",
                f"-cubelet-address={CUBELET_ADDRESS}",
                f"-socket={cri_socket}",
                f"-admin-socket={admin_socket}",
                f"-state-dir={workdir / 'state'}",
            ],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.STDOUT,
        )
    except (OSError, ValueError):
        # Popen failed before the context manager yielded: still remove the tmpdir.
        handle.stop()
        raise
    handle.proc = proc
    handle.note = f"started cube-enabled mux ({binary}) on {cri_socket}"
    try:
        deadline = time.monotonic() + MUX_START_TIMEOUT
        while time.monotonic() < deadline:
            if proc.poll() is not None:
                raise CliError(f"cri-multiplex 启动即退出（exit {proc.returncode}）")
            if os.path.exists(cri_socket) and os.path.exists(admin_socket):
                break
            time.sleep(0.2)
        else:
            raise CliError(f"cri-multiplex 在 {MUX_START_TIMEOUT:.0f}s 内未就绪")
        yield handle
    finally:
        handle.stop()


@dataclass
class TierResult:
    """One measurement for one tier and one path."""

    concurrency: int
    total: int
    path: str  # cri / native
    ok: int = 0
    err: int = 0
    avg: float = 0.0
    p50: float = 0.0
    p95: float = 0.0
    max: float = 0.0
    wall: float = 0.0
    error: str = ""


@dataclass
class TierSummary:
    """Summary for one tier (one row per concurrency/total pair)."""

    concurrency: int
    total: int
    rounds: int
    cri_runs: int = 0
    native_runs: int = 0
    cri_avg: float = 0.0
    cri_p50: float = 0.0
    cri_p95: float = 0.0
    native_avg: float = 0.0
    native_p50: float = 0.0
    native_p95: float = 0.0
    samples: list[TierResult] = field(default_factory=list)

    def _mean(self, path: str, attr: str, runs: int) -> float:
        if not runs:
            return 0.0
        return sum(getattr(item, attr) for item in self.samples if item.path == path and item.ok) / runs


@dataclass
class CubeScenario:
    """A single-path view over Cube results, for the generic job polling helpers."""

    path: str
    result: TierResult | None = None

    def stats(self) -> dict[str, float | None]:
        if self.result is None or not self.result.ok:
            return latency_stats([])
        return {
            "n": self.result.ok,
            "avg": round(self.result.avg, 1),
            "p50": round(self.result.p50, 1),
            "p95": round(self.result.p95, 1),
            "max": round(self.result.max, 1),
        }


class _CubeBackend:
    """``SandboxBackend`` for Cube's native HTTP API."""

    def __init__(self, job: "CubeBenchJob") -> None:
        self._job = job

    def create(self, template_id: str, *, timeout: int) -> str:
        body = self._job._post_json(
            "POST",
            "/sandboxes",
            {"templateID": template_id, "timeout": timeout},
        )
        sandbox_id = str(body.get("sandboxID") or body.get("sandboxId") or "")
        if not sandbox_id:
            raise CliError("create returned no sandboxID")
        return sandbox_id

    def delete(self, sandbox_id: str) -> bool:
        try:
            self._job._post_json("DELETE", f"/sandboxes/{sandbox_id}")
            return True
        except (CliError, OSError, ValueError):
            return False

    def list(self) -> list[str]:
        try:
            payload = self._job._post_json("GET", "/sandboxes")
        except (CliError, OSError, ValueError):
            return []
        items = payload.get("sandboxes") or payload.get("items") or payload.get("data") or []
        ids: list[str] = []
        for item in items if isinstance(items, list) else []:
            if isinstance(item, dict):
                sandbox_id = str(item.get("sandboxID") or item.get("sandboxId") or "")
                if sandbox_id:
                    ids.append(sandbox_id)
        return ids


class CubeBenchJob(BenchJob):
    """Run Cube benchmarks in the background."""

    def __init__(
        self,
        template_id: str,
        *,
        mode: str = "small",
        pairs: tuple[tuple[int, int], ...] | None = None,
        rounds: int = C50_ROUNDS,
        timeout: int = 600,
        paths: tuple[str, ...] | None = None,
    ) -> None:
        super().__init__(initial_phase="running")
        self.template_id = template_id
        self.mode = "c50" if mode == "c50" else "small"
        if self.mode == "c50":
            self.pairs = (C50_PAIR,)
            self.rounds = max(1, int(rounds))
        else:
            self.pairs = tuple(pairs or SMALL_PAIRS)
            self.rounds = 1
        self.timeout = timeout
        wanted = tuple(paths) if paths else PATHS
        cri_usable = "cri" in wanted and cri_available()
        self.paths = tuple(
            path
            for path, usable in (("cri", cri_usable), ("native", True))
            if usable and path in wanted
        )
        if "cri" in wanted and "cri" not in self.paths:
            # Do not silently degrade to native when CRI was requested.
            raise CliError(
                "CRI 链路不可用：缺 cube-e2e，且没有 cube-enabled multiplexer"
                "（可用 CUBE_E2E_BIN / CUBE_CRI_SOCKET / CUBE_MUX_BIN 指定）"
            )
        self.results: list[TierResult] = []
        self.phase_total = len(self.pairs) * self.rounds * len(self.paths)
        #: Where this run's multiplexer came from (started or reused).
        self.mux_note = ""
        self.backend: SandboxBackend = _CubeBackend(self)

    def scenario(self, name: str) -> CubeScenario:
        """Return the first recorded tier for ``name`` (``cri``/``native``)."""

        path = (name or "").split("-", 1)[0]
        result = next((item for item in self.results if item.path == path), None)
        return CubeScenario(path, result)

    # Transports
    def _cleanup(self) -> None:
        """Clear Cube-side sandboxes; failure is not fatal."""

        try:
            ids = backend_sandbox_ids("cube")
        except CliError:
            return
        if ids:
            destroy_sandboxes("cube", ids)

    def _post_json(self, method: str, path: str, body: dict | None = None) -> dict:
        status, raw = http.request(
            method,
            f"http://127.0.0.1:{CUBE_API_PORT}{path}",
            headers={"Content-Type": "application/json"},
            json_body=body,
            timeout=REQUEST_TIMEOUT,
        )
        if not 200 <= status < 300:
            raise CliError(f"{method} {path}: HTTP {status} {raw[:200]}")
        if not raw.strip():
            return {}
        try:
            return json.loads(raw)
        except json.JSONDecodeError as exc:
            raise CliError(f"{method} {path}: invalid JSON response") from exc

    def _native_tier(self, concurrency: int, total: int) -> TierResult:
        """Run native concurrent POSTs, then delete the batch."""

        result = TierResult(concurrency, total, "native")

        def create_one() -> tuple[float, str]:
            started = time.perf_counter()
            sandbox_id = self.backend.create(
                self.template_id, timeout=self.timeout
            )
            elapsed = (time.perf_counter() - started) * 1000
            return elapsed, sandbox_id

        samples: list[float] = []
        ids: list[str] = []
        started = time.perf_counter()
        with ThreadPoolExecutor(max_workers=max(1, concurrency)) as pool:
            futures = [pool.submit(create_one) for _ in range(total)]
            for future in futures:
                try:
                    elapsed, sandbox_id = future.result()
                except (CliError, OSError, ValueError) as exc:
                    result.err += 1
                    result.error = result.error or str(exc)[:160]
                    continue
                samples.append(elapsed)
                ids.append(sandbox_id)
        result.wall = (time.perf_counter() - started) * 1000
        if samples:
            result.ok = len(samples)
            result.avg = sum(samples) / len(samples)
            result.p50 = percentile_nearest(samples, 0.50)
            result.p95 = percentile_nearest(samples, 0.95)
            result.max = max(samples)
        if ids:
            destroy_sandboxes("cube", ids)
        return result

    def _cri_tier(self, concurrency: int, total: int, mux: MuxHandle | None = None) -> TierResult:
        """Run cube-e2e and parse its ``[CRIMetric]`` summary line."""

        result = TierResult(concurrency, total, "cri")
        cri_socket = mux.cri_endpoint if mux else "unix:///run/cri-multiplex.sock"
        admin_socket = mux.admin_endpoint if mux else "unix:///run/cri-multiplex.sock"
        command = [
            cube_e2e_bin(),
            "-mode", "concurr",
            "-c", str(concurrency),
            "-n", str(total),
            "-cri-socket", cri_socket,
            "-admin-socket", admin_socket,
            "-cube-api", f"http://127.0.0.1:{CUBE_API_PORT}",
            "-template", self.template_id,
            "-timeout", f"{max(60, self.timeout // 10)}s",
        ]
        started = time.perf_counter()
        try:
            completed = run(command, timeout=CRI_TIMEOUT)
        except CliError as exc:
            # CommandTimeout (and non-zero cube-e2e exits) are CliErrors.
            result.error = f"cube-e2e 执行失败: {exc}"[:160]
            result.wall = (time.perf_counter() - started) * 1000
            return result
        except OSError as exc:
            result.error = f"cube-e2e 无法执行: {exc}"[:160]
            result.wall = (time.perf_counter() - started) * 1000
            return result
        result.wall = (time.perf_counter() - started) * 1000
        text = completed.stdout or ""
        match = _CRI_METRIC.search(text)
        if match is None:
            tail = (text.strip().splitlines() or ["cube-e2e 无 CRIMetric 输出"])[-1]
            result.error = tail[:160]
            return result
        result.ok = int(match.group(3))
        result.err = int(match.group(4))
        result.avg = float(match.group(6))
        result.p50 = float(match.group(7))
        result.p95 = float(match.group(8))
        result.max = float(match.group(9))
        return result

    # Driver
    def _record(self, result: TierResult) -> None:
        with self._lock:
            self.results.append(result)
            self.phase_done += 1
        self._notify()

    def run(self, on_progress=None, *, only: str | None = None) -> list[TierResult]:
        """Run the benchmark; ``only`` selects ``cri`` or ``native``."""

        self._progress_cb = on_progress
        paths = tuple(path for path in self.paths if only is None or path == only)
        try:
            if not self.template_id:
                raise CliError("templateID is empty")
            if not paths:
                raise CliError(f"未知的压测链路: {only}")
            self.phase_total = len(self.pairs) * self.rounds * len(paths)
            self._notify()
            needs_mux = "cri" in paths
            mux_ctx = resolve_mux() if needs_mux else nullcontext(None)
            with mux_ctx as mux:
                if mux is not None:
                    self.mux_note = mux.note
                for concurrency, total in self.pairs:
                    for _round in range(self.rounds):
                        for path in paths:
                            if self._stop():
                                break
                            self._cleanup()
                            if path == "cri":
                                self._record(self._cri_tier(concurrency, total, mux))
                            else:
                                self._record(self._native_tier(concurrency, total))
        except (CliError, OSError) as exc:
            self.error = str(exc)
        finally:
            if not self.error and not self.cancelled and not any(
                item.ok for item in self.results
            ):
                # State a reason when everything fails; otherwise the page shows nothing.
                failures = sum(item.err for item in self.results)
                detail = next(
                    (item.error for item in self.results if item.error), ""
                )
                self.error = (
                    f"没有任何成功样本（失败 {failures} 次）"
                    + (f"：{detail}" if detail else "；检查 Cube 配额与 multiplexer 状态")
                )
            self._finish()
        return self.results

    # Reporting
    def summaries(self) -> list[TierSummary]:
        """Summarize per tier and path; each path is reported independently."""

        buckets: dict[tuple[int, int], list[TierResult]] = {}
        for result in self.results:
            buckets.setdefault((result.concurrency, result.total), []).append(result)
        summaries: list[TierSummary] = []
        for concurrency, total in sorted(buckets):
            samples = buckets[(concurrency, total)]
            cri = [item for item in samples if item.path == "cri" and item.ok]
            native = [item for item in samples if item.path == "native" and item.ok]
            summary = TierSummary(
                concurrency=concurrency,
                total=total,
                rounds=self.rounds,
                cri_runs=len(cri),
                native_runs=len(native),
                samples=samples,
            )
            for path, runs in (("cri", len(cri)), ("native", len(native))):
                if not runs:
                    continue
                setattr(summary, f"{path}_avg", summary._mean(path, "avg", runs))
                setattr(summary, f"{path}_p50", summary._mean(path, "p50", runs))
                setattr(summary, f"{path}_p95", summary._mean(path, "p95", runs))
            summaries.append(summary)
        return summaries

    def stats(self) -> dict[str, float]:
        """Return panel stats as a flat ``t{index}_*`` dict."""

        stats: dict[str, float] = {}
        for index, summary in enumerate(self.summaries()):
            stats[f"t{index}_c"] = float(summary.concurrency)
            stats[f"t{index}_n"] = float(summary.total)
            stats[f"t{index}_rounds"] = float(summary.rounds)
            for path, runs in (("cri", summary.cri_runs), ("native", summary.native_runs)):
                # Record failure counts even when a tier has no successful samples.
                errors = sum(item.err for item in summary.samples if item.path == path)
                if errors:
                    stats[f"t{index}_{path}_err"] = float(errors)
                if not runs:
                    continue
                for stat in ("avg", "p50", "p95"):
                    stats[f"t{index}_{path}_{stat}"] = getattr(summary, f"{path}_{stat}")
                stats[f"t{index}_{path}_runs"] = float(runs)
        return stats
