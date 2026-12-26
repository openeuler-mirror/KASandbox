"""Persisted UI preferences for the interactive installer."""

from __future__ import annotations

import json
from pathlib import Path
from typing import Any

from .paths import state_dir

#: Stack modes offered by the sandbox monitor, in display order.
MONITOR_STACKS = ("e2b", "cube", "agentenv", "all")

DEFAULT_MONITOR_STACK = "all"

#: UI languages offered by the interactive installer.
LANGUAGES = ("zh", "en")
DEFAULT_LANGUAGE = "zh"


def prefs_file() -> Path:
    return state_dir() / "ui-prefs.json"


def _load() -> dict[str, Any]:
    try:
        data = json.loads(prefs_file().read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def _save(data: dict[str, Any]) -> None:
    path = prefs_file()
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(data, ensure_ascii=False, indent=2), encoding="utf-8")
    except OSError:
        # Preferences are a convenience: a read-only state dir must not break the UI.
        pass


def monitor_stack(default: str = DEFAULT_MONITOR_STACK) -> str:
    """Return the persisted monitor stack, falling back to ``default``."""

    value = str(_load().get("monitor_stack", "")).strip().lower()
    if value in MONITOR_STACKS:
        return value
    return default if default in MONITOR_STACKS else DEFAULT_MONITOR_STACK


def set_monitor_stack(stack: str) -> str:
    """Persist the monitor stack and return the normalised value."""

    value = str(stack).strip().lower()
    if value not in MONITOR_STACKS:
        raise ValueError(f"unknown monitor stack: {stack!r}")
    data = _load()
    data["monitor_stack"] = value
    _save(data)
    return value


def language(default: str = DEFAULT_LANGUAGE) -> str:
    """Return the persisted UI language, falling back to Chinese."""

    value = str(_load().get("language", "")).strip().lower()
    if value in LANGUAGES:
        return value
    return default if default in LANGUAGES else DEFAULT_LANGUAGE


def set_language(lang: str) -> str:
    """Persist the UI language and return the normalised value."""

    value = str(lang).strip().lower()
    if value not in LANGUAGES:
        raise ValueError(f"unknown language: {lang!r}")
    data = _load()
    data["language"] = value
    _save(data)
    return value
