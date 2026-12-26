"""Process execution helpers and the logged command runner."""

from __future__ import annotations

import os
import shlex
import subprocess
from pathlib import Path
from typing import Sequence

from ..style import strip_terminal_sequences
from .errors import CliError
from .paths import log_dir


def run(
    args: Sequence[str],
    *,
    timeout: float | None = None,
    check: bool = False,
    cwd: Path | None = None,
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        list(args),
        check=check,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        errors="replace",
        timeout=timeout,
        cwd=str(cwd) if cwd else None,
    )


def output(args: Sequence[str], timeout: float | None = 5) -> str:
    try:
        result = run(args, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired):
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
    ) -> subprocess.CompletedProcess[str]:
        shown = shlex.join(args)
        if quiet:
            # Best-effort commands: log only, so expected failures do not alarm the operator.
            echo = False
        if self.stream is not None and echo:
            self.stream("$ " + shown.replace("\n", r"\n").replace("\r", r"\r"))
        self._append_log(f"$ {shown}\n")
        try:
            result = run(args, timeout=timeout, cwd=cwd)
        except subprocess.TimeoutExpired as exc:
            partial = exc.output or ""
            if isinstance(partial, bytes):
                partial = partial.decode(errors="replace")
            self._append_log(f"{partial}\n命令超时（{exc.timeout:g} 秒）\n")
            raise CliError(f"{args[0]} 执行超时（{exc.timeout:g} 秒）") from exc
        except OSError as exc:
            self._append_log(f"{exc}\n")
            raise CliError(f"无法运行 {args[0]} · {exc.strerror or exc}") from exc
        output_text = result.stdout or ""
        self._append_log(f"{output_text.rstrip()}\n退出码 {result.returncode}\n")
        if output_text and self.verbose and not quiet:
            if self.stream is not None and echo:
                self.stream(self._condense(output_text))
            else:
                print(output_text.rstrip())
        if check and result.returncode != 0:
            message = f"命令失败（{shlex.join(args)}，退出码 {result.returncode}）"
            if output_text and not quiet:
                tail = self._condense(output_text, keep=12)
                if tail:
                    message += f"\n{tail}"
            raise CliError(message)
        return result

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
