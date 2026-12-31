"""Template / Harbor management panel (Cube, E2B, AgentENV)."""

from __future__ import annotations

from ..engine import harbor_registry, template_agentenv, template_cube, template_e2b
from .base import InstallRequest, ProductSpec, ProductUnavailableError, UninstallRequest


class TemplatesProduct:
    """Manage-panel entry point; not used for install or uninstall."""

    scope = frozenset({"templates"})
    spec = ProductSpec(
        id="templates",
        label="模板 / Harbor",
        package="",
        description="Cube / E2B / AgentENV 模板与 Harbor 镜像的列表、构建、删除。",
        panel="manage",
        primary_action="MANAGE",
    )

    def optional_components(self):
        return ()

    def is_installed(self) -> bool:
        """Whether at least one template backend is available."""

        return (
            harbor_registry.harbor_available()
            or template_cube.cube_available()
            or template_e2b.e2b_available()
            or template_agentenv.agentenv_available()
        )

    def install_steps(self) -> list[tuple[str, str]]:
        return []

    def install(self, request: InstallRequest) -> None:
        raise ProductUnavailableError("模板 / Harbor 请用 MANAGE 或 `./kasandbox templates`")

    def uninstall(self, request: UninstallRequest) -> None:
        raise ProductUnavailableError("模板 / Harbor 面板不支持卸载")
