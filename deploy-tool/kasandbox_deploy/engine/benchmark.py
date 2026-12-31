"""Concurrent sandbox benchmark used by the manager's Benchmark page."""

from __future__ import annotations

import json
import re
import threading
import time
from collections.abc import Sequence
from concurrent.futures import ThreadPoolExecutor, as_completed
from dataclasses import dataclass, field

from ..core import http
from ..core.errors import CliError, CommandTimeout
from ..core.exec import run, run_json
from ..core.paths import CUBE_API_PORT, E2B_API_PORT, E2B_TEMPLATE_STORAGE
from ..translations import tr
from .sandbox_monitor import node_load
from .template_e2b import team_api_key

CREATE_TIMEOUT = 90.0
#: Sandbox lifetime in seconds (1 hour); the 15-minute default would auto-reclaim.
SANDBOX_TIMEOUT = 3600
#: Creation concurrency equals batch size; destruction uses fixed workers to limit load.
DESTROY_WORKERS = 8
#: Retry attempts for transient creation failures (e.g. concurrent placement errors).
CREATE_ATTEMPTS = 3
CREATE_RETRY_BACKOFF = 0.2

#: BURST uses the e2b SDK; fall back to raw HTTP when the SDK is unavailable.
_SDK_LOCK = threading.Lock()
_SDK_CLASS: object | None = None
_SDK_SANDBOXES: dict[str, object] = {}


def _sdk_class():
    """Return the cached e2b Sandbox class, or ``None`` if unavailable."""

    global _SDK_CLASS
    with _SDK_LOCK:
        if _SDK_CLASS is not None:
            return _SDK_CLASS
        import importlib.util
        import os

        if importlib.util.find_spec("e2b") is None:
            return None
        os.environ.setdefault("E2B_API_URL", f"http://127.0.0.1:{E2B_API_PORT}")
        os.environ.setdefault("E2B_HTTP_SSL", "false")
        os.environ.setdefault("E2B_DOMAIN", "e2b.app")
        os.environ.setdefault("E2B_API_KEY", team_api_key())
        from e2b import Sandbox  # noqa: PLC0415 - optional dependency

        _SDK_CLASS = Sandbox
        return Sandbox


def _sdk_kill(sandbox_id: str) -> bool:
    """Kill through the SDK handle; return ``False`` so HTTP can take over."""

    with _SDK_LOCK:
        sandbox = _SDK_SANDBOXES.pop(sandbox_id, None)
    if sandbox is None:
        return False
    try:
        sandbox.kill()
        return True
    except Exception:  # noqa: BLE001 - fall back to HTTP
        return False

@dataclass
class BenchItem:
    index: int
    sandbox_id: str = ""
    state: str = "creating"  # creating | starting | ready | failed
    error: str = ""
    created_at: float = 0.0
    started_at: float = 0.0  # Create request send time.
    ready_at: float = 0.0  # First observed ready time.
    owned: bool = True  # Created in this session (counted separately for destroy confirmation).
    backend: str = ""  # Source backend: e2b / cube / agentenv.


@dataclass
class BenchSnapshot:
    stack: str
    items: list[BenchItem] = field(default_factory=list)
    load: object | None = None
    message: str = ""
    events: tuple[str, ...] = ()
    avg_create_ms: float | None = None
    e2e_ms: float | None = None

    @property
    def ready(self) -> int:
        return sum(1 for item in self.items if item.state == "ready")

    @property
    def starting(self) -> int:
        return sum(1 for item in self.items if item.state == "starting")

    @property
    def creating(self) -> int:
        return sum(1 for item in self.items if item.state == "creating")

    @property
    def failed(self) -> int:
        return sum(1 for item in self.items if item.state == "failed")

    @property
    def total(self) -> int:
        return len(self.items)

    @property
    def pending(self) -> int:
        """Creating plus starting; polling can stop when this is zero."""

        return self.creating + self.starting

def _base(stack: str) -> str:
    return (
        f"http://127.0.0.1:{CUBE_API_PORT}"
        if stack == "cube"
        else f"http://127.0.0.1:{E2B_API_PORT}"
    )


def _headers(stack: str) -> dict[str, str]:
    if stack == "e2b":
        key = team_api_key()
        if not key:
            raise CliError(
                tr(
                    "缺少 E2B Team API Key；无法访问沙箱 API",
                    "Missing E2B Team API key; cannot call the sandbox API",
                )
            )
        return {"X-API-Key": key}
    return {}


def cube_container_ids() -> list[str]:
    """Return Cube container IDs, which match sandbox IDs."""

    result = run(["cubecli", "container", "list"], timeout=20)
    if result.returncode != 0:
        return []
    ids: list[str] = []
    for line in (result.stdout or "").splitlines()[1:]:
        parts = line.split()
        if parts:
            ids.append(parts[0])
    return ids


def live_sandbox_ids_by_backend() -> dict[str, list[str]]:
    """Return live sandbox IDs grouped by backend.

    Query failures propagate instead of looking like an empty backend.
    """

    return {name: live_sandbox_ids(name) for name in ("e2b", "cube", "agentenv")}


def live_sandbox_ids(stack: str) -> list[str]:
    """Return live sandbox IDs; ``all`` merges every backend.

    HTTP errors, invalid JSON and transport failures raise CliError so callers
    cannot mistake an auth/500 failure for an empty sandbox list.
    """

    if stack == "all":
        ids: list[str] = []
        for name in ("e2b", "cube", "agentenv"):
            ids.extend(live_sandbox_ids(name))
        return ids
    if stack == "agentenv":
        from .sandbox_monitor import list_agentenv_sandboxes

        return [row.sandbox_id for row in list_agentenv_sandboxes()]

    data = http.get_json(
        f"{_base(stack)}/sandboxes", headers=_headers(stack), timeout=15
    )
    if isinstance(data, dict):
        data = data.get("sandboxes") or data.get("data") or []
    ids: list[str] = []
    for item in data if isinstance(data, list) else []:
        if isinstance(item, dict):
            sandbox_id = str(item.get("sandboxID") or item.get("sandboxId") or "")
            if sandbox_id:
                ids.append(sandbox_id)
    return ids


def backend_sandbox_ids(stack: str) -> list[str]:
    """Return all sandbox IDs for a backend; Cube adds container IDs."""

    ids = list(live_sandbox_ids(stack))
    if stack == "cube":
        for sandbox_id in cube_container_ids():
            if sandbox_id not in ids:
                ids.append(sandbox_id)
    return ids


def _delete_sandbox(stack: str, sandbox_id: str) -> bool:
    """Delete one sandbox; only HTTP 2xx and 404 count as removed."""

    if stack == "agentenv":
        return run(["aenv", "delete", sandbox_id], timeout=40).returncode == 0
    if stack == "e2b" and _sdk_kill(sandbox_id):
        return True
    status, _body = http.request(
        "DELETE",
        f"{_base(stack)}/sandboxes/{sandbox_id}",
        headers=_headers(stack),
        timeout=20,
    )
    return 200 <= status < 300 or status == 404


def destroy_sandboxes(stack: str, ids: list[str]) -> int:
    """Delete sandboxes one by one and return the success count.

    A timeout/failure on one sandbox must not abort the rest of the cleanup.
    """

    removed = 0
    for sandbox_id in ids:
        try:
            ok = _delete_sandbox(stack, sandbox_id)
        except (CliError, OSError):
            ok = False
        if ok:
            removed += 1
    return removed


def _template_items(payload) -> list[dict]:
    if isinstance(payload, (list, dict)):
        data = payload
    else:
        try:
            data = json.loads(payload or "[]")
        except json.JSONDecodeError as exc:
            raise CliError("Template response is not valid JSON") from exc
    if isinstance(data, dict):
        data = data.get("templates") or data.get("data") or []
    return [item for item in data if isinstance(item, dict)] if isinstance(data, list) else []


def _template_files_present(item: dict) -> bool:
    """Return whether the template's local sandbox files still exist."""

    build_id = str(item.get("buildID") or "").strip()
    if not build_id:
        return True
    try:
        return (E2B_TEMPLATE_STORAGE / build_id).is_dir()
    except OSError:
        return True


def _aenv_sandbox_id(text: str) -> str:
    """Extract the sandbox ID from ``aenv start -d`` output."""

    match = re.search(
        r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}",
        text,
    )
    if match:
        return match.group(0)
    for line in reversed([item.strip() for item in text.splitlines() if item.strip()]):
        if " " not in line:
            return line
    return ""


def _pick_agentenv_template() -> str:
    try:
        data = run_json(
            ["aenv", "template", "list", "--output", "json"],
            timeout=60,
            check=True,
        )
    except OSError as exc:
        raise CliError(f"aenv 不可用: {exc}") from exc
    except CliError as exc:
        raise CliError(
            f"aenv template list failed; verify that the AgentENV service is running: {exc}"
        ) from exc
    items = (
        data
        if isinstance(data, list)
        else (data.get("templates") or data.get("items") or [])
        if isinstance(data, dict)
        else []
    )
    for item in items if isinstance(items, list) else []:
        if not isinstance(item, dict):
            continue
        status = str(
            item.get("status") or item.get("state") or item.get("buildStatus") or ""
        ).lower()
        template_id = str(
            item.get("templateID") or item.get("templateId")
            or item.get("id") or item.get("alias") or item.get("name") or ""
        )
        if template_id and status in ("", "ready", "available", "active", "running"):
            return template_id
    raise CliError("No AgentENV template available; build one with aenv pull first")


def pick_template(stack: str) -> str:
    """Return the newest READY template, preferring one whose local files exist."""

    if stack == "agentenv":
        return _pick_agentenv_template()
    data = http.get_json(
        f"{_base(stack)}/templates",
        headers=_headers(stack),
        timeout=15,
    )

    def fresh_key(item: dict) -> str:
        return str(
            item.get("updatedAt")
            or item.get("createdAt")
            or item.get("created_at")
            or ""
        )

    items = sorted(_template_items(data), key=fresh_key, reverse=True)
    ready = [
        item
        for item in items
        if str(item.get("status") or item.get("buildStatus") or "").lower()
        in ("ready", "running")
    ]
    usable = [item for item in ready if _template_files_present(item)]
    for item in usable or ready:
        # E2B uses buildStatus; Cube uses status.
        status = str(
            item.get("status") or item.get("buildStatus") or item.get("state") or ""
        ).lower()
        template_id = str(item.get("templateID") or item.get("templateId") or "")
        if template_id and status in ("ready", "running"):
            return template_id
    raise CliError(f"{stack} has no READY template; create a template first")


class BenchmarkRun:
    """Own worker threads, per-sandbox state, and events."""

    def __init__(
        self,
        stack: str,
        count: int,
        template_id: str,
        existing: list[str] | None = None,
    ) -> None:
        self.stack = stack
        self.count = count
        self.template_id = template_id
        existing_ids = list(existing or [])
        seeded: list[BenchItem] = []
        if stack == "all" and not existing_ids:
            # ALL view: seed in backend order, tagged by backend for grouping.
            grouped = live_sandbox_ids_by_backend()
            for name in ("e2b", "cube", "agentenv"):
                for sandbox_id in grouped.get(name, []):
                    seeded.append(
                        BenchItem(
                            index=len(seeded),
                            sandbox_id=sandbox_id,
                            state="ready",
                            owned=False,
                            backend=name,
                        )
                    )
        else:
            for sandbox_id in existing_ids:
                seeded.append(
                    BenchItem(
                        index=len(seeded),
                        sandbox_id=sandbox_id,
                        state="ready",
                        owned=False,
                        backend="" if stack == "all" else stack,
                    )
                )
        self.items = seeded + [
            BenchItem(index=len(seeded) + offset, backend=stack if stack != "all" else "")
            for offset in range(count)
        ]
        self._lock = threading.Lock()
        self._pool: ThreadPoolExecutor | None = None
        self._load = None  # Cached host load, reused by progress callbacks.
        self.events: list[str] = []
        self._last_failure_logged = False
        self._last_retry_logged = False
        self._destroying = False
        #: Confirmed-deleted IDs; refresh() must not re-add them as external leftovers.
        self._vanished: set[str] = set()
        self._batch_started: float | None = None
        self._batch_finished: float | None = None

    # Events
    def log(self, text: str) -> None:
        """Append one event line to the bounded event log."""

        with self._lock:
            self.events.append(f"{time.strftime('%H:%M:%S')}  {text}")
            self.events = self.events[-40:]

    #: Compatibility alias for callers of the previous private method.
    _log = log

    # Creation
    def start(self) -> None:
        if self.count <= 0:
            return
        self._batch_started = time.monotonic()
        self._batch_finished = None
        self._log(f"Creating {self.count} sandboxes concurrently (template {self.template_id})")
        self._pool = ThreadPoolExecutor(max_workers=max(1, self.count))
        for item in self.items:
            if item.state == "creating":
                self._pool.submit(self._create_one, item)

    def add_batch(self, count: int, template_id: str | None = None) -> None:
        """Append a batch and start creating it."""

        if count <= 0:
            return
        if template_id:
            self.template_id = template_id
        with self._lock:
            start_index = max((item.index for item in self.items), default=-1) + 1
            new_items = [
                BenchItem(
                    index=start_index + offset,
                    backend=self.stack if self.stack != "all" else "",
                )
                for offset in range(count)
            ]
            self.items.extend(new_items)
            self.count = count
        self._batch_started = time.monotonic()
        self._batch_finished = None
        self._log(f"Creating {count} sandboxes concurrently (template {self.template_id})")
        if self._pool:
            self._pool.shutdown(wait=False, cancel_futures=True)
        self._pool = ThreadPoolExecutor(max_workers=max(1, count))
        for item in new_items:
            self._pool.submit(self._create_one, item)

    def _provision_sandbox(self) -> str:
        """Send one create request and return the sandbox ID."""

        if self.stack == "agentenv":
            try:
                result = run(
                    [
                        "aenv", "start", self.template_id, "-d",
                        "--timeout", str(SANDBOX_TIMEOUT),
                    ],
                    timeout=120,
                    merge_stderr=False,
                )
            except CommandTimeout as exc:
                # A timed-out detached start may already have created a
                # sandbox; remove it when its ID made it into partial output.
                partial = _aenv_sandbox_id(str(exc.output or ""))
                if partial:
                    try:
                        run(["aenv", "delete", partial], timeout=40, check=False)
                    except (CliError, OSError):
                        pass
                raise
            sandbox_id = _aenv_sandbox_id(result.stdout or "")
            if result.returncode != 0 or not sandbox_id:
                if sandbox_id:
                    try:
                        run(["aenv", "delete", sandbox_id], timeout=40, check=False)
                    except (CliError, OSError):
                        pass
                detail = ((result.stdout or "") + (result.stderr or "")).strip()
                raise CliError(detail[-120:] or "aenv start failed")
            return sandbox_id
        if self.stack == "e2b":
            sandbox_class = _sdk_class()
            if sandbox_class is not None:
                try:
                    sandbox = sandbox_class.create(
                        self.template_id, timeout=SANDBOX_TIMEOUT
                    )
                except Exception as exc:  # noqa: BLE001 - SDK exception types vary
                    raise CliError(f"Sandbox.create failed: {exc}") from exc
                sandbox_id = str(getattr(sandbox, "sandbox_id", "") or "")
                if not sandbox_id:
                    raise CliError("Sandbox.create returned no sandbox_id")
                with _SDK_LOCK:
                    _SDK_SANDBOXES[sandbox_id] = sandbox
                return sandbox_id
        payload = http.request_json(
            "POST",
            f"{_base(self.stack)}/sandboxes",
            headers=_headers(self.stack),
            json_body={"templateID": self.template_id, "timeout": SANDBOX_TIMEOUT},
            timeout=60,
            expected=(200, 201, 202),
        )
        if not isinstance(payload, dict):
            raise CliError("Create response is not a JSON object")
        sandbox_id = str(payload.get("sandboxID") or payload.get("sandboxId") or "")
        if not sandbox_id:
            raise CliError(str(payload.get("message") or "Create failed"))
        return sandbox_id

    def _create_one(self, item: BenchItem) -> None:
        """Create one sandbox, retrying transient failures."""

        with self._lock:
            item.started_at = time.monotonic()
        error = ""
        for attempt in range(1, CREATE_ATTEMPTS + 1):
            try:
                sandbox_id = self._provision_sandbox()
            except (CliError, json.JSONDecodeError, OSError) as exc:
                error = str(exc)[:160]
                if attempt < CREATE_ATTEMPTS:
                    with self._lock:
                        log_retry = not self._last_retry_logged
                        self._last_retry_logged = True
                    if log_retry:
                        self._log(f"Create retried: {error[:120]}")
                    time.sleep(CREATE_RETRY_BACKOFF * attempt)
                    continue
                break
            with self._lock:
                item.sandbox_id = sandbox_id
                item.state = "starting"
                item.created_at = time.monotonic()
            return
        with self._lock:
            item.state = "failed"
            item.error = error[:120]
            first = not self._last_failure_logged
            self._last_failure_logged = True
        if first:
            self._log(f"Create failed: {error[:120]}")

    # State
    def _live_ids(self) -> set[str]:
        if self.stack == "all":
            return {
                sandbox_id
                for ids in live_sandbox_ids_by_backend().values()
                for sandbox_id in ids
            }
        return set(live_sandbox_ids(self.stack))

    def refresh(self, *, resample_load: bool = True, load=None) -> BenchSnapshot:
        """Refresh instance states; ``resample_load=False`` reuses cached load."""

        if resample_load:
            self._load = node_load()
        elif self._load is None:
            # First refresh: reuse the caller's sample to avoid another 0.4s wait.
            self._load = load if load is not None else node_load()
        try:
            if self.stack == "all":
                by_backend = live_sandbox_ids_by_backend()
                live = {
                    sandbox_id
                    for ids in by_backend.values()
                    for sandbox_id in ids
                }
            else:
                ids = live_sandbox_ids(self.stack)
                live = set(ids)
                by_backend = {self.stack: sorted(live)}
        except CliError as exc:
            # Keep the previous items untouched: pruning based on an empty
            # result caused by a failed query would hide live sandboxes.
            message = tr(
                f"刷新失败，保留当前状态: {exc}",
                f"Refresh failed; keeping the current state: {exc}",
            )
            self._log(message)
            return self.snapshot(message=message)
        now = time.monotonic()
        with self._lock:
            for item in list(self.items):
                if item.state == "destroying":
                    if item.sandbox_id not in live:
                        self.items = [other for other in self.items if other is not item]
                    continue
                if item.state not in ("starting", "ready"):
                    continue
                if item.sandbox_id and item.sandbox_id in live:
                    if item.state != "ready":
                        item.ready_at = now
                    item.state = "ready"
                elif item.state == "starting" and item.created_at:
                    if now - item.created_at > CREATE_TIMEOUT:
                        item.state = "failed"
                        item.error = "Timed out waiting for ready"
                else:
                    # Drop sandboxes left over from a previous session.
                    self.items = [other for other in self.items if other is not item]
            # Append externally created or untracked live sandboxes; skip in-progress creates.
            if not any(item.state == "creating" for item in self.items):
                tracked = {item.sandbox_id for item in self.items if item.sandbox_id}
                next_index = max((item.index for item in self.items), default=-1) + 1
                for name, ids in by_backend.items():
                    for sandbox_id in ids:
                        if sandbox_id in tracked or sandbox_id in self._vanished:
                            continue
                        self.items.append(
                            BenchItem(
                                index=next_index,
                                sandbox_id=sandbox_id,
                                state="ready",
                                owned=False,
                                backend=name if self.stack == "all" else self.stack,
                            )
                        )
                        tracked.add(sandbox_id)
                        next_index += 1
        just_finished = False
        with self._lock:
            ready = sum(1 for item in self.items if item.state == "ready")
            pending = sum(1 for item in self.items if item.state in ("creating", "starting"))
            total = len(self.items)
            failed = sum(1 for item in self.items if item.state == "failed")
            if pending == 0 and self._batch_started and self._batch_finished is None:
                self._batch_finished = now
                just_finished = True
        # Log "create finished" once, and not after destruction starts (counts would shrink).
        if just_finished and not self._destroying:
            self._log(f"Create finished: ready {ready}/{total}, failed {failed}")
        return self.snapshot()

    def snapshot(self, message: str = "", *, refresh_load: bool = False) -> BenchSnapshot:
        if refresh_load or self._load is None:
            self._load = node_load()
        with self._lock:
            items = [
                BenchItem(
                    index=item.index,
                    sandbox_id=item.sandbox_id,
                    state=item.state,
                    error=item.error,
                    created_at=item.created_at,
                    started_at=item.started_at,
                    ready_at=item.ready_at,
                    owned=item.owned,
                    backend=item.backend,
                )
                for item in self.items
            ]
            events = tuple(self.events[-8:])
        durations = [
            item.ready_at - item.started_at
            for item in items
            if item.ready_at and item.started_at and item.ready_at >= item.started_at
        ]
        avg_ms = (sum(durations) / len(durations) * 1000) if durations else None
        with self._lock:
            started, finished = self._batch_started, self._batch_finished
        e2e_ms = (finished - started) * 1000 if started and finished else None
        return BenchSnapshot(
            stack=self.stack,
            items=items,
            load=self._load,
            message=message,
            events=events,
            avg_create_ms=avg_ms,
            e2e_ms=e2e_ms,
        )

    def pending(self) -> int:
        with self._lock:
            return sum(1 for item in self.items if item.state in ("creating", "starting"))

    def destroy_async(self, ids: Sequence[str], on_progress=None, workers: int = DESTROY_WORKERS) -> bool:
        """Destroy confirmed sandbox IDs in the background.

        ``ids`` must contain only the IDs shown in the UI confirmation; never
        expand it by querying the backend's live sandbox list.
        """

        confirmed = list(dict.fromkeys(item for item in ids if item))
        should_log = ""
        with self._lock:
            if self._destroying:
                return False
            if self.stack not in ("e2b", "cube", "agentenv"):
                should_log = "unsupported"
            elif not confirmed and not any(item.state == "failed" for item in self.items):
                should_log = "empty"
            else:
                self._destroying = True
                targets = set(confirmed)
                for item in self.items:
                    if item.sandbox_id in targets and item.state != "failed":
                        item.state = "destroying"
        if should_log:
            # Do not call _log while holding the lock (non-reentrant deadlock).
            if should_log == "unsupported":
                self._log(f"{self.stack.upper()} does not support destroy yet")
            else:
                self._log("No sandboxes to destroy on this backend")
            return False
        thread = threading.Thread(
            target=self.destroy,
            kwargs={"ids": confirmed, "on_progress": on_progress, "workers": workers},
            daemon=True,
        )
        thread.start()
        return True

    def destroy(
        self,
        on_progress=None,
        workers: int = DESTROY_WORKERS,
        *,
        ids: Sequence[str] | None = None,
    ) -> str:
        """Destroy confirmed sandboxes concurrently and report progress."""

        try:
            return self._destroy_locked_core(
                ids=ids, workers=workers or DESTROY_WORKERS, on_progress=on_progress
            )
        finally:
            self._destroying = False

    def _destroy_locked_core(
        self,
        *,
        ids: Sequence[str] | None = None,
        workers: int,
        on_progress=None,
    ) -> str:
        if self.stack not in ("e2b", "cube", "agentenv"):
            return f"{self.stack.upper()} does not support destroy yet"
        if ids is None:
            requested = [item.sandbox_id for item in self.items if item.sandbox_id]
        else:
            requested = list(dict.fromkeys(item for item in ids if item))
        failed_count = sum(1 for item in self.items if item.state == "failed")
        # Remove failed placeholders immediately; they have no real sandbox.
        if failed_count:
            with self._lock:
                self.items = [item for item in self.items if item.state != "failed"]
            self._log(f"Removed {failed_count} failed placeholders")
        if not requested:
            if failed_count:
                return f"Removed {failed_count} failed placeholders"
            return "No sandboxes to destroy on this backend"
        if requested:
            self._log(f"Destroying {len(requested)} sandboxes on this backend")
            # Report one frame immediately so the page shows "destroying" without waiting.
            if on_progress is not None:
                on_progress(self.snapshot())
        def delete_one(sandbox_id: str) -> bool:
            try:
                return _delete_sandbox(self.stack, sandbox_id)
            except (CliError, OSError):
                return False

        removed = 0
        with ThreadPoolExecutor(max_workers=max(1, min(workers, max(1, len(requested))))) as pool:
            futures = {pool.submit(delete_one, sandbox_id): sandbox_id for sandbox_id in requested}
            for future in as_completed(futures):
                sandbox_id = futures[future]
                try:
                    ok = future.result()
                except Exception:  # noqa: BLE001 - continue on failure
                    ok = False
                if not ok:
                    continue
                removed += 1
                with self._lock:
                    self._vanished.add(sandbox_id)
                    if len(self._vanished) > 4096:      # Cap set growth on long benchmarks.
                        self._vanished = set(list(self._vanished)[-2048:])
                    self.items = [
                        item
                        for item in self.items
                        if item.sandbox_id != sandbox_id
                    ]
                if on_progress is not None:
                    on_progress(self.snapshot())
        if self._pool:
            self._pool.shutdown(wait=False, cancel_futures=True)
        self._destroying = False
        if requested:
            self._log(f"Destroy finished: {removed}/{len(requested)}")
            return f"Destroyed {removed}/{len(requested)} sandboxes"
        return f"Removed {failed_count} failed placeholders"
