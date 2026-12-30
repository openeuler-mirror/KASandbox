"""Shared terminal presentation for installation and removal steps."""

from __future__ import annotations

import sys
import threading
from typing import Protocol, Sequence

from ..translations import step_title, tr
from ..style import paint, terminal_width, visible_width, wrap_text

#: Label column width for aligned step notes; must fit the longest label,
#: including ``/run/cri-multiplex.sock`` (23 columns).
NOTE_LABEL_WIDTH = 24


class StepProgress(Protocol):
    """Progress sink used by the step runner."""

    def begin(self, step_id: str) -> None: ...

    def process(self, text: str) -> None: ...

    def finish(
        self,
        step_id: str,
        *,
        ok: bool,
        notes: Sequence[tuple[str, str]] = (),
        detail: str = "",
        skipped: bool = False,
    ) -> None: ...




class ConsoleTaskPanel:
    """Print step titles and the commands each step runs."""

    def __init__(
        self,
        steps: Sequence[tuple[str, str]],
        *,
        out=None,
        show_commands: bool = False,
        indent: int = 0,
    ) -> None:
        self._titles = dict(steps)
        self._order = {step_id: offset for offset, (step_id, _) in enumerate(steps, 1)}
        self._total = len(steps)
        self._out = out if out is not None else sys.stdout
        self._show_commands = show_commands
        self._output_lock = threading.Lock()
        self._indent = " " * indent
        self._step_indent = "  " + self._indent
        self._detail_indent = "      " + self._indent

    def _write(self, text: str) -> None:
        with self._output_lock:
            self._out.write(text + "\n")
            self._out.flush()

    def _wrapped(self, text: str, indent: str) -> None:
        limit = max(2, terminal_width() - visible_width(indent))
        for line in wrap_text(text, limit, indent=indent):
            self._write(line.rstrip())

    def _note_line(self, label: str, value: str) -> None:
        """Print a note with aligned label/value columns."""

        pad = " " * max(0, NOTE_LABEL_WIDTH - visible_width(label))
        prefix = self._detail_indent + label + pad + "  "
        width = max(4, terminal_width() - visible_width(prefix))
        chunks = wrap_text(str(value), width) or [""]
        self._write(prefix + chunks[0])
        continuation = " " * visible_width(prefix)
        for chunk in chunks[1:]:
            self._write(continuation + chunk)

    def prompt(self, text: str) -> None:
        """Write an interactive prompt without a trailing newline."""

        with self._output_lock:
            self._out.write(self._detail_indent + text)
            self._out.flush()

    def end_prompt(self) -> None:
        """Finish an interactive prompt line that was not terminated by input echo."""

        with self._output_lock:
            self._out.write("\n")
            self._out.flush()

    # Protocol

    def begin(self, step_id: str) -> None:
        position = self._order.get(step_id)
        number = f"[{position:02d}/{self._total:02d}] " if position else ""
        title = step_title(self._titles.get(step_id, step_id))
        self._wrapped(paint(number + title, 51, bold=True), self._step_indent)

    def process(self, text: str) -> None:
        for raw in text.splitlines():
            if not raw.strip():
                continue
            line = raw.rstrip()
            # Dim commands so results and warnings stand out.
            if line.startswith("$ "):
                if not self._show_commands:
                    continue
                line = paint(line, 244)
            self._wrapped(line, self._detail_indent)

    def finish(
        self,
        step_id: str,
        *,
        ok: bool,
        notes: Sequence[tuple[str, str]] = (),
        detail: str = "",
        skipped: bool = False,
    ) -> None:
        for label, value in notes:
            self._note_line(label, value)
        if detail:
            self._wrapped(detail, self._detail_indent)
        if skipped:
            self._write(self._detail_indent + paint(tr("跳过，恢复起点之前", "Skipped: before resume point"), 244))
        else:
            label, color = (tr("完成", "Done"), 46) if ok else (tr("失败", "FAILED"), 196)
            # Verdict only; no timing.
            self._wrapped(paint(label, color, bold=True), self._detail_indent)
