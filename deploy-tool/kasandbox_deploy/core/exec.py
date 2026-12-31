"""Process execution helpers and the logged command runner."""

from __future__ import annotations

import json
import os
import shlex
import subprocess
from pathlib import Path
from typing import Any, Mapping, Sequence

from ..style import strip_terminal_sequences
from ..translations import tr
from .errors import CliError, CommandTimeout
from .paths import log_dir


def _decode(value: str | bytes | None) -> str:
    if isinstance(value, bytes):
        return value.decode(errors="replace")
    return value or ""


def run(
    args: Sequence[str],
    *,
    timeout: float | None = None,
    check: bool = False,
    cwd: Path | None = None,
    merge_stderr: bool = True,
    input: str | None = None,
    env: Mapping[str, str] | None = None,
) -> subprocess.CompletedProcess[str]:
    """Run a command with captured output.

    ``merge_stderr`` defaults to the historical behaviour (stderr folded into
    stdout).  Machine-readable commands such as ``-o json`` must pass
    ``merge_stderr=False`` so warnings cannot corrupt the payload.  Literal
    stdin and extra environment variables are supported so secrets never have
    to appear in the process argument list.
    """

    kwargs: dict[str, Any] = {
        "check": check,
        "stdout": subprocess.PIPE,
        "stderr": subprocess.STDOUT if merge_stderr else subprocess.PIPE,
        "text": True,
        "errors": "replace",
        "timeout": timeout,
        "cwd": str(cwd) if cwd else None,
        "env": dict(env) if env is not None else None,
    }
    if input is None:
        kwargs["stdin"] = subprocess.DEVNULL
    else:
        kwargs["input"] = input
    try:
        return subprocess.run(list(args), **kwargs)
    except subprocess.TimeoutExpired as exc:
        partial = _decode(exc.output)
        seconds = f"{exc.timeout:g}" if exc.timeout is not None else "?"
        raise CommandTimeout(
            tr(
                f"{Path(str(args[0])).name} 执行超时（{seconds} 秒）",
                f"{Path(str(args[0])).name} timed out after {seconds}s",
            ),
            partial,
        ) from exc


def run_json(
    args: Sequence[str],
    *,
    timeout: float | None = None,
    cwd: Path | None = None,
    check: bool = False,
) -> Any:
    """Run a command whose stdout must be JSON and return the decoded value.

    Stderr is kept separate: ``helm``/``kubectl`` warnings are common and must
    not turn valid JSON into a parse failure.  Invalid JSON raises
    :class:`CliError` with a clipped copy of the raw output, which makes the
    actual command failure visible instead of silently returning an empty list.
    """

    result = run(args, timeout=timeout, cwd=cwd, merge_stderr=False)
    raw = result.stdout or ""
    if check and result.returncode != 0:
        detail = (result.stderr or raw).strip()[:500]
        raise CliError(
            tr(
                f"命令失败（退出码 {result.returncode}）: {shlex.join(args)}"
                + (f"\n{detail}" if detail else ""),
                f"Command failed (exit {result.returncode}): {shlex.join(args)}"
                + (f"\n{detail}" if detail else ""),
            )
        )
    if not raw.strip():
        return {}
    try:
        return json.loads(raw)
    except json.JSONDecodeError as exc:
        raise CliError(
            tr(
                f"命令输出的 JSON 无法解析: {shlex.join(args)}\n{raw[:500]}",
                f"Invalid JSON from command: {shlex.join(args)}\n{raw[:500]}",
            )
        ) from exc


def output(args: Sequence[str], timeout: float | None = 5) -> str:
    try:
        result = run(args, timeout=timeout)
    except (OSError, CliError):
        return ""
    return result.stdout.strip() if result.returncode == 0 else ""


class CommandRunner:
    """Run commands for one flow, logging to ``<log_dir>/<current_step>.log``."""

    #: Optional line sink (the TASK panel) for echoing commands and output.
    stream = None

    def __init__(self, *, verbose: bool = False, log_name: str = "install") -> None:
        self.verbose = verbose
        self.stream = None
        self.current_step = log_name
        directory = log_dir()
        directory.mkdir(parents=True, exist_ok=True)
        os.chmod(directory, 0o700)

    def _log_path(self) -> Path:
        return log_dir() / f"{self.current_step}.log"

    def log(self, shown: str, stdout: str) -> None:
        """Append one command record to the current step log."""

        self._append_log(f"$ {shown}\n{stdout}\n")

    def _append_log(self, text: str) -> None:
        with self._log_path().open("a", encoding="utf-8") as handle:
            handle.write(strip_terminal_sequences(text))

    def run(
        self,
        args: Sequence[str],
        *,
        timeout: float | None = None,
        cwd: Path | None = None,
        check: bool = True,
        echo: bool = True,
        quiet: bool = False,
        merge_stderr: bool = True,
        input: str | None = None,
        env: Mapping[str, str] | None = None,
    ) -> subprocess.CompletedProcess[str]:
        shown = shlex.join(args)
        if quiet:
            # Best-effort commands: log only, so expected failures do not alarm the operator.
            echo = False
        if self.stream is not None and echo:
            self.stream("$ " + shown.replace("\n", r"\n").replace("\r", r"\r"))
        self._append_log(f"$ {shown}\n")
        try:
            result = run(
                args,
                timeout=timeout,
                cwd=cwd,
                merge_stderr=merge_stderr,
                input=input,
                env=env,
            )
        except CommandTimeout as exc:
            if exc.output:
                self._append_log(f"{exc.output.rstrip()}\n")
            self._append_log(f"{exc}\n")
            raise
        except OSError as exc:
            self._append_log(f"{exc}\n")
            raise CliError(f"无法运行 {args[0]} · {exc.strerror or exc}") from exc
        output_text = result.stdout or ""
        log_text = output_text
        if not merge_stderr and result.stderr:
            log_text = f"{output_text}{result.stderr}"
        self._append_log(f"{log_text.rstrip()}\n退出码 {result.returncode}\n")
        if output_text and self.verbose and not quiet:
            if self.stream is not None and echo:
                self.stream(self._condense(output_text))
            else:
                print(output_text.rstrip())
        if check and result.returncode != 0:
            message = f"命令失败（{shlex.join(args)}，退出码 {result.returncode}）"
            error_text = f"{output_text}\n{result.stderr or ''}" if not merge_stderr else output_text
            if error_text.strip() and not quiet:
                tail = self._condense(error_text, keep=12)
                if tail:
                    message += f"\n{tail}"
            raise CliError(message)
        return result

    def run_json(
        self,
        args: Sequence[str],
        *,
        timeout: float | None = None,
        cwd: Path | None = None,
        check: bool = True,
        echo: bool = True,
    ) -> Any:
        """Logging variant of :func:`run_json`."""

        result = self.run(
            args,
            timeout=timeout,
            cwd=cwd,
            check=check,
            echo=echo,
            merge_stderr=False,
        )
        raw = result.stdout or ""
        if not raw.strip():
            return {}
        try:
            return json.loads(raw)
        except json.JSONDecodeError as exc:
            raise CliError(
                tr(
                    f"命令输出的 JSON 无法解析: {shlex.join(args)}\n{raw[:500]}",
                    f"Invalid JSON from command: {shlex.join(args)}\n{raw[:500]}",
                )
            ) from exc

    @staticmethod
    def _condense(output_text: str, *, keep: int = 20) -> str:
        """Trim long output for display; the full text stays in the log."""

        lines = output_text.rstrip().splitlines()
        if len(lines) <= keep:
            return output_text.rstrip()
        head, tail = lines[:6], lines[-(keep - 7):]
        omitted = len(lines) - len(head) - len(tail)
        return "\n".join([*head, f"…（省略 {omitted} 行，完整输出见日志）", *tail])

    def text(
        self,
        args: Sequence[str],
        *,
        timeout: float | None = None,
        cwd: Path | None = None,
    ) -> str:
        return self.run(args, timeout=timeout, cwd=cwd).stdout.strip()
