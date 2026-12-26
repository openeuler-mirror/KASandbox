"""Product definitions, installers and package registry."""

from __future__ import annotations

from .agentenv import AgentEnvProduct
from .base import (
    InstallRequest,
    MONITOR_PACKAGES,
    MonitorPackage,
    ProductInstaller,
    ProductSpec,
    ProductUnavailableError,
    ReservedProduct,
    UninstallRequest,
)
from .cube import CubeProduct
from .e2b import E2BProduct
from .kasandbox import KasandboxProduct
from .templates import TemplatesProduct

PRODUCT_INSTALLERS: dict[str, ProductInstaller] = {
    product.spec.id: product
    for product in (
        KasandboxProduct(),
        E2BProduct(),
        CubeProduct(),
        AgentEnvProduct(),
        TemplatesProduct(),
    )
}

PRODUCT_DEFS = [product.spec.as_dict() for product in PRODUCT_INSTALLERS.values()]

def install_product_defs() -> list[dict[str, str | bool]]:
    """Install-panel rows shown on the home screen."""

    return [item for item in PRODUCT_DEFS if str(item.get("panel") or "install") != "manage"]


def manage_product_defs() -> list[dict[str, str | bool]]:
    """Manage-panel rows shown in the separate MANAGE section."""

    return [item for item in PRODUCT_DEFS if str(item.get("panel") or "install") == "manage"]


def resolve_installer(product_id: str) -> ProductInstaller:
    """Resolve an installer by product id; ``all`` aliases ``kasandbox`` for legacy records."""

    if product_id == "all":
        product_id = "kasandbox"
    installer = PRODUCT_INSTALLERS.get(product_id)
    if installer is None:
        raise ProductUnavailableError(f"未知安装子项: {product_id}")
    return installer


def get_product(product_id: str) -> ProductInstaller:
    """Backwards-compatible alias for :func:`resolve_installer`."""

    return resolve_installer(product_id)


def product_definition(product_id: str) -> dict[str, str | bool]:
    """Return display metadata for a product id."""

    return resolve_installer(product_id).spec.as_dict()


def product_ids(*, include_all: bool = False) -> list[str]:
    """Return selectable product ids in dashboard order."""

    return list(PRODUCT_INSTALLERS)


def inventory_packages() -> list[str]:
    """Every RPM probed on nodes: product packages plus monitor packages."""

    packages = [
        str(definition["package"])
        for definition in PRODUCT_DEFS
        if str(definition.get("package") or "").strip()
    ]
    packages.extend(monitor.rpm for monitor in MONITOR_PACKAGES)
    return packages


def display_packages() -> list[tuple[str, str]]:
    """(label, rpm) pairs rendered in the dashboard versions panel."""

    rows = [
        (str(definition["label"]), str(definition["package"]))
        for definition in PRODUCT_DEFS
        if str(definition.get("package") or "").strip()
    ]
    rows.extend((monitor.label, monitor.rpm) for monitor in MONITOR_PACKAGES)
    return rows


__all__ = [
    "InstallRequest",
    "MONITOR_PACKAGES",
    "MonitorPackage",
    "PRODUCT_DEFS",
    "PRODUCT_INSTALLERS",
    "ProductInstaller",
    "ProductSpec",
    "ProductUnavailableError",
    "ReservedProduct",
    "UninstallRequest",
    "display_packages",
    "get_product",
    "install_product_defs",
    "inventory_packages",
    "manage_product_defs",
    "product_definition",
    "product_ids",
    "resolve_installer",
]
