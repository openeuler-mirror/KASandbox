"""Product definitions, installers and package registry."""

from __future__ import annotations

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
from .e2b import E2BProduct
from .kasandbox import KasandboxProduct
from .templates import TemplatesProduct
from ..translations import tr

try:
    from .agentenv import AgentEnvProduct
except ModuleNotFoundError as exc:
    # Only the #500 module file itself may be absent in this checkout.  A
    # missing third-party dependency raised *inside* agentenv must not be
    # hidden as "product not implemented".
    if exc.name != f"{__name__}.agentenv":
        raise
    # AgentENV lives in a separate PR (#500).  Keep the product slot so the
    # dashboard, CLI choices and status order stay stable; selecting it fails
    # with a clear "not implemented" message instead of an import crash.
    AgentEnvProduct = None  # type: ignore[assignment,misc]

try:
    from .cube import CubeProduct
except ModuleNotFoundError as exc:
    if exc.name != f"{__name__}.cube":
        raise
    CubeProduct = None  # type: ignore[assignment,misc]


def _reserved_product(
    product_id: str,
    label: str,
    package: str,
    description: str,
    unavailable_reason: str,
) -> ReservedProduct:
    """Build a stable registry placeholder for an installer shipped elsewhere."""

    product = ReservedProduct()
    product.spec = ProductSpec(
        id=product_id,
        label=label,
        package=package,
        description=description,
        implemented=False,
        unavailable_reason=unavailable_reason,
    )
    product.scope = frozenset()
    return product


def _product_installers() -> list[ProductInstaller]:
    installers: list[ProductInstaller] = [KasandboxProduct(), E2BProduct()]
    if CubeProduct is not None:
        installers.append(CubeProduct())
    else:
        installers.append(
            _reserved_product(
                "cube",
                "Cube",
                "cubesandbox",
                "Cube sandbox control plane and guest runtime.",
                tr(
                    "Cube 安装器未包含在本次构建中（需要 PR #500 的 products/cube.py 模块）",
                    "The Cube installer is not part of this build "
                    "(requires products/cube.py from PR #500)",
                ),
            )
        )
    if AgentEnvProduct is not None:
        installers.append(AgentEnvProduct())
    else:
        installers.append(
            _reserved_product(
                "agentenv",
                "AgentENV",
                "agentenv",
                "在 Kubernetes 节点离线部署 AgentENV CRI。",
                tr(
                    "AgentENV 安装器未包含在本次构建中（需要 PR #500 的 products/agentenv.py 模块）",
                    "The AgentENV installer is not part of this build "
                    "(requires products/agentenv.py from PR #500)",
                ),
            )
        )
    installers.append(TemplatesProduct())
    return installers


PRODUCT_INSTALLERS: dict[str, ProductInstaller] = {
    product.spec.id: product for product in _product_installers()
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


def product_ids() -> list[str]:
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
