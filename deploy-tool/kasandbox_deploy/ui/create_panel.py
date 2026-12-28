"""Template-creation flow definitions shared with the template panel.

The old standalone creation page was never reachable; only the build/push
form definitions are used by the inline actions in ``templates_panel``.
"""

from __future__ import annotations

from dataclasses import dataclass, field

from ..core.bundle import default_bundle
from ..core.bundle_compat import load_bundle_compat
from ..engine import harbor_registry, template_agentenv, template_cube, template_e2b
from ..translations import tr


@dataclass
class Field:
    key: str
    label: str
    default: str = ""
    hint: str = ""


@dataclass
class CreateFlow:
    stack: str
    fields: list[Field] = field(default_factory=list)
    values: dict[str, str] = field(default_factory=dict)
    action: object | None = None
    ok_title: str = ""


def flow_for(stack: str) -> CreateFlow:
    """Describe the form and engine call for each stack."""

    if stack == "cube":
        flow = CreateFlow(
            stack=stack,
            fields=[
                Field("image", tr("镜像", "IMAGE"), template_cube.default_guest_image(),
                      tr("模板名按镜像自动生成；镜像须提供 49999/health",
                         "The template name is derived from the image; the image must expose 49999/health")),
            ],
            ok_title=tr("构建成功", "BUILD OK"),
        )
        flow.action = lambda v: template_cube.create_from_image(v["image"])
        return flow
    if stack == "e2b":
        flow = CreateFlow(
            stack=stack,
            fields=[
                Field("image", tr("镜像", "IMAGE"), template_e2b.default_build_image(),
                      tr("模板名按镜像自动生成；已存在的 ready 模板会跳过",
                         "The template name is derived from the image; existing ready templates are skipped")),
            ],
            ok_title=tr("构建成功", "BUILD OK"),
        )
        flow.action = lambda v: template_e2b.create_template(v["image"])
        return flow
    if stack == "agentenv":
        flow = CreateFlow(
            stack=stack,
            fields=[
                Field("image", tr("OCI 引用", "OCI REFERENCE"), template_agentenv.default_pull_image(),
                      tr("模板名按镜像自动生成；已存在的 ready 模板会跳过",
                         "The template name is derived from the image; existing ready templates are skipped")),
            ],
            ok_title=tr("构建成功", "BUILD OK"),
        )
        flow.action = lambda v: template_agentenv.pull_template(v["image"])
        return flow
    default_source = load_bundle_compat(
        default_bundle("agentenv")
    ).agentenv_template_image
    default_tag = default_source.rsplit(":", 1)[-1] if ":" in default_source else "latest"
    flow = CreateFlow(
        stack=stack,
        fields=[
            Field("source", tr("本地镜像", "LOCAL IMAGE"), default_source,
                  tr(f"已有本地镜像引用，例如 {default_source}", f"Existing local image reference, e.g. {default_source}")),
            Field("target", tr("仓库", "REPOSITORY"), "openeuler", tr("要推送到 Harbor 的仓库名", "Repository name to push to Harbor")),
            Field("tag", tr("标签", "TAG"), default_tag, tr(f"镜像标签（默认 {default_tag}）", f"Image tag (default {default_tag})")),
        ],
        ok_title=tr("推送成功", "PUSH OK"),
    )
    flow.action = lambda v: harbor_registry.push_image(
        v["source"], v["target"], tag=v.get("tag") or "latest"
    )
    return flow
