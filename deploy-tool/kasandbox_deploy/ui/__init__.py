"""Interactive dashboard UI."""

from __future__ import annotations

from typing import TYPE_CHECKING

from .dashboard import DashboardService
from .loop import interactive_loop
from .view import HomeView

if TYPE_CHECKING:
    from ..core.state import StateStore


def render_home(state: StateStore) -> int:
    """Render the dashboard once, without an interactive loop."""

    view = HomeView(DashboardService())
    return view.render(state)


__all__ = ["DashboardService", "HomeView", "interactive_loop", "render_home"]
