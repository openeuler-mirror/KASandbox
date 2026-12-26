"""Derive template aliases from image references for Cube, E2B, and AgentENV."""

from __future__ import annotations

import re


def alias_from_image(image: str, *, max_len: int = 63, fallback: str = "template") -> str:
    """Derive a template alias from an image reference."""

    leaf = (image or "").strip().split("/")[-1]
    alias = re.sub(r"[^a-z0-9]+", "-", leaf.lower()).strip("-")
    alias = alias[:max_len].rstrip("-")
    if not alias or not alias[0].isalnum():
        return fallback
    return alias
