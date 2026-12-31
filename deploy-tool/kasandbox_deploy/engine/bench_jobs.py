"""Shared lifecycle helpers for benchmark jobs and the sandbox backend contract."""

from __future__ import annotations

import threading
from typing import Any, Protocol, runtime_checkable


class BenchJob:
    """Common cancel / progress / completion state for benchmark jobs.

    Subclasses only implement their measurement loops; cancelling, progress
    callbacks and the final ``done``/``cancelled`` transition live here so the
    three benchmark jobs cannot drift apart again.
    """

    def __init__(self, *, initial_phase: str = "running") -> None:
        self.phase = initial_phase
        self.phase_done = 0
        self.phase_total = 0
        self.error = ""
        self._abort = False
        self._cancel = threading.Event()
        self._lock = threading.Lock()
        self._progress_cb: Any = None

    # Control

    def cancel(self) -> None:
        self._cancel.set()

    @property
    def cancelled(self) -> bool:
        return self._cancel.is_set()

    def _stop(self) -> bool:
        return self._abort or self.cancelled

    # Progress

    def _notify(self, sample: float | None = None) -> None:
        if self._progress_cb is not None:
            self._progress_cb(self.phase, self.phase_done, self.phase_total, sample)

    def _begin(self, on_progress: Any, total: int | None = None) -> None:
        """Install the progress callback and optionally reset the planned total."""

        self._progress_cb = on_progress
        if total is not None:
            self.phase_total = total
        self._notify()

    def _finish(self) -> None:
        """Mark the job finished (or cancelled) and emit the final progress event."""

        self.phase = "cancelled" if self.cancelled else "done"
        self.phase_done = self.phase_total
        self._notify()


@runtime_checkable
class SandboxBackend(Protocol):
    """Minimal sandbox transport every benchmark runner can rely on.

    ``create`` returns the new sandbox id, ``delete`` reports whether the
    sandbox was actually removed (so failed ids can be retained), and ``list``
    returns the ids currently known to the backend for diagnostics/cleanup.
    """

    def create(self, template_id: str, *, timeout: int) -> str:
        ...

    def delete(self, sandbox_id: str) -> bool:
        ...

    def list(self) -> list[str]:
        ...
