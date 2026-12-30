"""Generic step runner: state transitions, logging, and skip/resume semantics."""

from __future__ import annotations

import io
import os
import sys
from contextlib import redirect_stdout
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Callable, Sequence

from ..core.env import now_iso
from ..core.errors import CliError
from ..core.exec import CommandRunner
from ..core.paths import log_dir
from ..translations import step_title, tr
from ..style import kv_line, strip_terminal_sequences
from .progress import StepProgress

if TYPE_CHECKING:
    from ..core.state import StateStore


class StepOutputTee:
    """Tee step stdout to the panel and the step log."""

    def __init__(self, panel: StepProgress | None, log_buffer) -> None:
        self._panel = panel
        self._log = log_buffer
        self._out = sys.stdout
        self._buffer = ""

    def write(self, text: str) -> int:
        self._buffer += text
        while "\n" in self._buffer:
            line, self._buffer = self._buffer.split("\n", 1)
            self._emit(line)
        self._log.write(text)
        return len(text)

    def flush(self) -> None:
        if self._buffer:
            self._emit(self._buffer)
            self._buffer = ""

    def prompt(self, text: str) -> str:
        """Ask for terminal input while keeping prompt and answer on one line."""

        self.flush()
        self._log.write(text)
        if self._panel is not None and hasattr(self._panel, "prompt"):
            self._panel.prompt(text)
        else:
            self._out.write(text)
            self._out.flush()
        try:
            answer = sys.stdin.readline()
        except KeyboardInterrupt:
            self._end_prompt()
            raise
        if answer == "":
            self._end_prompt()
            self._log.write("\n")
            raise EOFError
        answer = answer.rstrip("\r\n")
        self._log.write(answer + "\n")
        return answer

    def _end_prompt(self) -> None:
        if self._panel is not None and hasattr(self._panel, "end_prompt"):
            self._panel.end_prompt()
        else:
            self._out.write("\n")
            self._out.flush()

    def _emit(self, line: str) -> None:
        if self._panel is None:
            print(line, file=self._out, flush=True)
        elif line.strip():
            self._panel.process(line)


@dataclass(frozen=True)
class Step:
    """One install step; ``check`` runs after ``fn`` and gates success."""

    id: str
    title: str
    fn: Callable[[], list[tuple[str, str]]]
    check: Callable[[], bool] | None = None


class StepRunner:
    """Execute steps and track state for the given product ``owners``."""

    def __init__(
        self,
        state: StateStore,
        owners: Sequence[str],
        *,
        verbose: bool = False,
        command_runner: CommandRunner | None = None,
        progress: StepProgress | None = None,
        log_prefix: str = "",
    ) -> None:
        self.state = state
        self.owners = tuple(owners)
        self.verbose = verbose
        self.command_runner = command_runner
        self.progress = progress
        self.log_prefix = log_prefix
        directory = log_dir()
        directory.mkdir(parents=True, exist_ok=True)
        os.chmod(directory, 0o700)

    # State helpers

    def _step_status(self, step_id: str) -> str:
        return self.state.step_status(self.owners[0], step_id)

    def _set_step(self, step_id: str, value: str) -> None:
        for owner in self.owners:
            self.state.set_step_status(owner, step_id, value)

    def _set_records(self, **fields: object) -> None:
        for owner in self.owners:
            record = self.state.product(owner)
            record.update(fields)
        self.state.save()

    # Execution

    def execute(
        self,
        steps: Sequence[Step],
        *,
        resume_from: str | None = None,
        meta: dict[str, object] | None = None,
    ) -> None:
        step_ids = [step.id for step in steps]
        # Reject a resume step outside this flow; otherwise every step is skipped.
        if resume_from is not None and resume_from not in step_ids:
            raise CliError(tr(
                f"恢复步骤 {resume_from} 不在当前安装步骤中，可用: {', '.join(step_ids) or '无'}",
                f"Resume step {resume_from} is not part of this install flow; available: {', '.join(step_ids) or 'none'}",
            ))
        # A previous success must not suppress the requested restart or its successors.
        start = step_ids.index(resume_from) if resume_from else 0
        for index, step_id in enumerate(step_ids):
            if index >= start:
                self._set_step(step_id, "pending")
            elif self._step_status(step_id) != "done":
                self._set_step(step_id, "skipped")

        fields: dict[str, object] = {
            "status": "running", "failed_step": None, "started_at": now_iso(),
            "completed_at": "", "log_path": "",
        }
        if meta:
            fields.update(meta)
        self._set_records(**fields)

        for step in steps:
            self.run_step(step, step_ids)

        self._set_records(status="complete", completed_at=now_iso(), failed_step=None)

    def run_step(self, step: Step, step_ids: Sequence[str]) -> None:
        status = self._step_status(step.id)
        if status in ("done", "skipped"):
            if self.progress is None:
                print(tr(f"  {step.title}  跳过，恢复起点之前", f"  {step_title(step.title)}  skipped: before resume point"))
            else:
                self.progress.begin(step.id)
                self.progress.finish(step.id, ok=True, skipped=True)
            return
        self._set_step(step.id, "running")
        log_name = self.log_prefix + step.id
        log_path = log_dir() / f"{log_name}.log"
        try:
            run_logged_step(step, log_path, self.command_runner, self.progress, position=step_ids.index(step.id) + 1)
        except (Exception, KeyboardInterrupt) as exc:
            interrupted = isinstance(exc, KeyboardInterrupt)
            self._set_step(step.id, "failed")
            self._set_records(
                status="interrupted" if interrupted else "failed",
                failed_step=step.id,
                log_path=str(log_path),
            )
            raise
        self._set_step(step.id, "done")


def run_logged_step(
    step: Step,
    log_path: Path,
    runner: CommandRunner | None,
    progress: StepProgress | None,
    *,
    position: int,
) -> None:
    """Execute and verify one step with consistent terminal and log output."""
    if progress is None:
        print(f"\n  [{position:02d}] {step.title}", flush=True)
    else:
        progress.begin(step.id)
    previous_step = runner.current_step if runner is not None else ""
    previous_stream = runner.stream if runner is not None else None
    if runner is not None:
        runner.current_step = log_path.stem
        runner.stream = progress.process if progress is not None else None
    buffer = io.StringIO()
    tee = StepOutputTee(progress, buffer)
    try:
        log_path.write_text(f"{now_iso()}  {step.title}\n", encoding="utf-8")
        with redirect_stdout(tee):
            notes = step.fn()
            if step.check is not None:
                try:
                    passed = bool(step.check())
                except Exception as exc:
                    raise CliError(tr(f"成功校验未通过，校验异常：{exc}", f"Post-check failed: {exc}")) from exc
                if not passed:
                    raise CliError(tr("成功校验未通过", "Post-check failed"))
    except (Exception, KeyboardInterrupt) as exc:
        interrupted = isinstance(exc, KeyboardInterrupt)
        detail = tr("操作中断", "Interrupted") if interrupted else str(exc) or type(exc).__name__
        append_log(log_path, buffer.getvalue())
        append_log(log_path, detail)
        if progress is not None:
            progress.finish(step.id, ok=False, detail=detail)
        if interrupted:
            print(tr(f"  {step.title}中断 · 日志 {log_path}", f"  {step_title(step.title)} interrupted · log {log_path}"), file=sys.stderr)
            raise
        raise CliError(tr(f"{step.title}失败 · {detail}\n  日志 {log_path}", f"{step_title(step.title)} failed · {detail}\n  Log {log_path}")) from exc
    finally:
        tee.flush()
        if runner is not None:
            runner.current_step = previous_step
            runner.stream = previous_stream
    append_log(log_path, buffer.getvalue())
    append_log(log_path, "\n".join(f"{label}: {value}" for label, value in notes))
    if progress is None:
        for label, value in notes:
            print("  " + kv_line(label, value))
        print("      " + tr("完成", "Done"), flush=True)
    else:
        progress.finish(step.id, ok=True, notes=notes)


def append_log(log_path, text: str) -> None:
    if not text:
        return
    try:
        with log_path.open("a", encoding="utf-8") as handle:
            handle.write(strip_terminal_sequences(text))
            if not text.endswith("\n"):
                handle.write("\n")
    except OSError:
        pass
