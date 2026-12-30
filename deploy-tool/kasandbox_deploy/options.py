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
    #: Old .env policy: ask in a TTY, always migrate user edits, or use new defaults.
    env_migration: str = "ask"


@dataclass(frozen=True)
class UninstallOptions:
    product: str = "kasandbox"
    yes: bool = False
    #: Backwards-compatible boolean form.  ``stop_harbor=True`` maps to the
    #: ``remove`` harbour mode below; new callers should pass ``harbor``.
    stop_harbor: bool = False
    purge_runtime_data: bool = False
    verbose: bool = False
    drained: bool = False
    #: What to do with Harbor containers: ``stop`` (default; data kept),
    #: ``remove`` (compose down; data kept), or ``keep`` (leave running).
    harbor: str = "stop"

    def __post_init__(self) -> None:
        if self.harbor not in ("stop", "remove", "keep"):
            raise ValueError(f"unknown Harbor mode: {self.harbor!r}")
        if self.stop_harbor and self.harbor == "stop":
            object.__setattr__(self, "harbor", "remove")
