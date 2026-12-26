"""User-facing error type shared by all layers."""

from __future__ import annotations


class CliError(RuntimeError):
    """Reported to the user without a traceback."""
