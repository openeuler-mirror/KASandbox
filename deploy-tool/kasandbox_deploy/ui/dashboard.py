"""Dashboard data service with cached cluster and product probes."""

from __future__ import annotations

from ..core.inventory import (
    local_inventory,
    probe_all_nodes,
    reset_inventory_caches,
)
from ..core.k8s import k8s_data, reset_k8s_cache
from ..products import PRODUCT_INSTALLERS, inventory_packages


class DashboardService:
    def __init__(self) -> None:
        self._installed: dict[str, bool] | None = None

    # -- product status ----------------------------------------------------------

    def refresh_installed(self) -> None:
        self._installed = {
            product_id: installer.is_installed()
            for product_id, installer in PRODUCT_INSTALLERS.items()
        }

    def installed(self, product_id: str) -> bool:
        if self._installed is None:
            self.refresh_installed()
        return bool(self._installed.get(product_id, False))

    # -- cluster snapshot ----------------------------------------------------------

    def cluster(self) -> tuple[list[dict[str, str]], list[dict[str, str]]] | None:
        return k8s_data()

    def probe(self, nodes: list[dict[str, str]]) -> dict[str, dict[str, str]]:
        return probe_all_nodes(nodes, inventory_packages())

    def local_node_inventory(self) -> dict[str, str]:
        return local_inventory(inventory_packages())

    # -- cache invalidation ----------------------------------------------------------

    def invalidate(
        self,
        *,
        refresh_environment: bool = False,
        refresh_packages: bool = False,
    ) -> None:
        reset_k8s_cache()
        reset_inventory_caches(
            environment=refresh_environment,
            packages=refresh_packages,
        )
        if refresh_packages:
            self._installed = None
