import codecs
from dataclasses import dataclass
from typing import Dict, List, Optional, Tuple

from e2b.sandbox.os_type import OsType


def _resolve_output_encoding(os_type: Optional[OsType], encoding: Optional[str]) -> str:
    """Select a byte-to-text decoder that supports incremental output with replacement."""
    selected = (
        encoding
        if encoding is not None
        else ("gbk" if os_type == "windows" else "utf-8")
    )
    factory = codecs.getincrementaldecoder(selected)
    try:
        probe = factory(errors="replace").decode(b"", final=False)
    except (AssertionError, TypeError, ValueError) as exc:
        raise ValueError(
            f"{selected!r} cannot decode command output with replacement"
        ) from exc
    if not isinstance(probe, str):
        raise ValueError(f"{selected!r} must be a text encoding")
    return selected


def _get_command_shell(os_type: Optional[OsType], cmd: str) -> Tuple[str, List[str]]:
    """
    Resolve the shell command and args used to run a user command for a given
    guest OS. Internal helper.
    """
    if os_type == "windows":
        return "powershell.exe", ["-NoLogo", "-NonInteractive", "-Command", cmd]
    if os_type == "android":
        return "/system/bin/sh", ["-c", cmd]

    return "/bin/bash", ["-l", "-c", cmd]


@dataclass
class ProcessInfo:
    """
    Information about a command, PTY session or start command running in the sandbox as process.
    """

    pid: int
    """
    Process ID.
    """

    tag: Optional[str]
    """
    Custom tag used for identifying special commands like start command in the custom template.
    """

    cmd: str
    """
    Command that was executed.
    """

    args: List[str]
    """
    Command arguments.
    """

    envs: Dict[str, str]
    """
    Environment variables used for the command.
    """

    cwd: Optional[str]
    """
    Executed command working directory.
    """
