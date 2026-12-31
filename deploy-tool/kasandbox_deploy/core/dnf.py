"""dnf helpers with offline-first removal.

Plain ``dnf remove`` can stall on metadata retries offline, so try cache-only forms first.
"""

from __future__ import annotations

from typing import Sequence

from .env import rpm_query
from .errors import CliError
from .exec import CommandRunner


def remove_packages(
    runner: CommandRunner,
    packages: Sequence[str],
    *,
    timeout: float = 600,
) -> None:
    packages = [name for name in packages if name]
    if not packages:
        return
    attempts = (
        [
            "dnf", "-C", "--noplugins", "-y", "remove",
            "--setopt=clean_requirements_on_remove=False", *packages,
        ],
        [
            "dnf", "--noplugins", "-y", "remove",
            "--setopt=clean_requirements_on_remove=False", *packages,
        ],
        [
            "dnf", "-y", "remove",
            "--setopt=clean_requirements_on_remove=False",
            "--setopt=timeout=20", "--setopt=retries=1", *packages,
        ],
    )
    last_error: Exception | None = None
    for args in attempts:
        try:
            runner.run(args, timeout=timeout, check=False)
        except (CliError, OSError) as exc:
            # core.exec raises CommandTimeout (a CliError) on timeouts, so the
            # next cache-only/offline fallback is still attempted.
            last_error = exc
        if all(rpm_query(name) == "missing" for name in packages):
            return
    remaining = [name for name in packages if rpm_query(name) != "missing"]
    detail = f"（最后一次错误：{last_error}）" if last_error else ""
    raise CliError(f"卸载失败，仍存在: {', '.join(remaining)}{detail}")
