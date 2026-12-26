"""Typed command options shared by the CLI and the interactive UI.

Actions take these dataclasses instead of ``argparse.Namespace`` objects so
the UI can drive the same code path without fabricating parser output.
"""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class InstallOptions:
    bundle: str | None = None
    product: str = "kasandbox"
    yes: bool = False
    strict_disk: bool = False
    resume_from: str | None = None
    verbose: bool = False
    optional: tuple[str, ...] = ()
    config: str | None = None
    drained: bool = False


@dataclass(frozen=True)
class UninstallOptions:
    product: str = "kasandbox"
    yes: bool = False
    stop_harbor: bool = False
    purge_runtime_data: bool = False
    verbose: bool = False
    drained: bool = False
