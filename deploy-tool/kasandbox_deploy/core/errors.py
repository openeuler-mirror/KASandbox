"""User-facing error type shared by all layers."""

from __future__ import annotations


class CliError(RuntimeError):
    """Reported to the user without a traceback."""


class CommandTimeout(CliError):
    """A child process exceeded its timeout.

    Subclassing :class:`CliError` keeps command timeouts on the same user-facing
    error path as every other command failure.  ``output`` carries whatever the
    timed-out process wrote before it was killed so loggers can preserve it.
    """

    def __init__(self, message: str, output: str = "") -> None:
        super().__init__(message)
        self.output = output
